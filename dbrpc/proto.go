// Package dbrpc is the client/server DB: it serves an embedded ClassAd log
// (package db) over a message transport (CEDAR in production), with out-of-order
// request multiplexing so a slow call never head-of-line-blocks others on the same
// connection. See DESIGN.md.
package dbrpc

import (
	"encoding/binary"
	"errors"

	"github.com/PelicanPlatform/classad/collections"
)

// op is the request opcode (first byte of a request frame's body).
type op uint8

const (
	opBegin      op = 1 // -> txnID
	opCommit     op = 2 // [txnID] -> status; payload = conflicted keys
	opAbort      op = 3 // [txnID]
	opNewAd      op = 4 // [txnID][key][adText]
	opDestroyAd  op = 5 // [txnID][key]
	opSetAttr    op = 6 // [txnID][key][name][expr]
	opDeleteAttr op = 7 // [txnID][key][name]
	opLookupAd   op = 8 // [txnID][key] -> [adText]
	opLookupAttr op = 9 // [txnID][key][name] -> [value]

	// Streaming reads (no txnID: they read the committed store). Each streams zero or
	// more result frames (stStream) then a terminator (stStreamEnd), all under one id.
	opQuery       op = 10 // [limit i32][constraint] -> stream of [adText] (limit<=0 = all)
	opMatchSorted op = 11 // [limit i32][jobText] -> stream of [adText] (ranked)
	opWatch       op = 12 // [cursor] -> stream of [eventType u8][key][adText]; long-lived
	opWatchStop   op = 13 // [watchReqID u64] -> cancels a running opWatch
	opOrdered     op = 14 // [index i32][partition] -> stream of [signature u64][adText]

	// opAggregate is a server-side GROUP BY: the server scans the constraint
	// match, buckets rows by the group-by column tuple in a hash map, and streams
	// one row per group. Request: [constraint][nGroup i32]{[col]}[nAgg i32]
	// {[func u8][arg]}. Response: stream of a frame per group, each carrying the
	// nGroup group values then the nAgg aggregate values (all as strings, in
	// order), then a terminator.
	opAggregate op = 15

	// Diagnostics and index/hot-set management. Each carries a leading [table].
	opDiag    op = 16 // [table][flags? u32] -> [json Diagnostics] (storage stats, hot attrs, indexes, suggestions)
	opExplain op = 17 // [table][constraint] -> [json db.QueryExplain] (query access path)
	opAdmin   op = 18 // [table][action][nArgs i32]{[arg]} -> [message]; mutating (refused read-only)

	// Table catalog management.
	opCreateTable op = 19 // [table] -> status; mutating
	opDropTable   op = 20 // [table] -> status; mutating
	opListTables  op = 21 // -> [n i32]{[name]}

	// opMatchTables is cross-table matchmaking (bilateral Requirements/Rank):
	// [reqTable][resTable][keyAttr][reqWhere][targetWhere][limit i32] -> stream of
	// [requestKey][resourceKey][rank] (best-ranked first, up to limit per request).
	opMatchTables op = 22

	// opMatchExplain explains the match plan for one request against a resource table:
	// [reqTable][jobSelector][resTable][targetWhere] -> [json db.MatchExplain]. The server
	// takes the first request in reqTable matching jobSelector and reports how matchmaking
	// it against resTable would execute (slot-side probe rewrite + index pushdown), with the
	// resource-side filter targetWhere (WHERE TARGET / NOPREEMPT) melded into the plan.
	opMatchExplain op = 23

	// opWatchHead returns an opaque cursor at the current head of a table's change log:
	// [table] -> [cursor]. A client uses it to start a Watch that streams only subsequent
	// changes (no replay of current contents) -- the "tail from now" path.
	opWatchHead op = 24

	// Snapshot / restore, ADMINISTRATOR or DAEMON; a snapshot of a table that is not
	// encrypted, DAEMON-only (see db.Snapshot, streamSnapshot). Chunked so an arbitrarily large
	// database never buffers whole in memory. Snapshot streams out (stStream frames, like
	// a query); restore streams in as a sequence of chunk frames under one reqID, which
	// the server spools to a temp file (in receive order -- handled inline in the read
	// loop, not the concurrent dispatch path) and then restores from.
	opSnapshot     op = 25 // [table] -> stream of [chunk] (stStream) then stStreamEnd
	opRestore      op = 26 // [table] -> begins a chunked restore upload on this reqID
	opRestoreChunk op = 27 // [chunk] appended to the active restore
	opRestoreEnd   op = 28 // ends the upload; server restores from the spooled file, then replies

	// Archive (history) tables: append-only, rotated, newest-first queries.
	opArchiveCreate  op = 29 // [name][json ArchiveConfig] -> status; mutating
	opArchiveAppend  op = 30 // [name][adText] -> status; mutating
	opArchiveQuery   op = 31 // [name][limit i32][constraint] -> stream of [adText], newest first
	opArchiveList    op = 32 // -> [n i32]{[name]}
	opArchiveRotate  op = 33 // [name] -> [dropped i32]; enforce retention (server clock); mutating
	opDeleteWhere    op = 34 // [table][constraint] -> [removed i32]; bulk delete-by-constraint, mutating
	opQueryRaw       op = 35 // [table][limit i32][constraint] -> stream of [oldClassAdText]; wire-form, AST-free relay
	opCommitIdem     op = 36 // [txnID][idemKey] -> status (like opCommit) + durable idempotency marker; opt-in exactly-once, mutating
	opQueryRawProj   op = 37 // [table][limit i32][constraint][nattrs i32]{[attr]} -> stream of [oldClassAdText] projected to attrs (+ MyType/TargetType); server-side projection so only requested attributes cross the wire
	opCreateTableMem op = 38 // [table] -> status; create a RAM-only (non-persistent) table; mutating
	opTableToMemory  op = 39 // [table] -> status; drop an existing table's on-disk backing (ADMINISTRATOR or DAEMON); mutating

	// Materialized views: cardinality-limited in-memory aggregates maintained from the base
	// table's change stream. The definition rides as a JSON db.ViewSpec (like opArchiveCreate).
	opCreateView op = 40 // [name][json db.ViewSpec] -> status; mutating
	opDropView   op = 41 // [name] -> status; mutating
	opListViews  op = 42 // -> [n i32]{[name]}

	// Point-in-time query: like opQuery but with a wall-clock instant; the server
	// resolves it to the per-shard commit sequence current then (time travel).
	opQueryAsOf op = 43 // [table][limit i32][asOfUnixNanos u64][constraint] -> stream of [adText]

	// Bulk ad write: apply many NewClassAd in one round-trip within a transaction,
	// collapsing the per-ad request/ack chatter that makes a large batch a multi-second
	// flush over the wire. Payload is a count then that many [key][adText] pairs; the
	// reply lists the ads the server rejected (bad text) by index so the caller can log
	// them and treat the rest as applied -- mirroring opNewAd's skip-the-bad-ad behavior.
	// The whole frame must fit MaxMessageSize, so a caller chunks a large batch across
	// several of these ops on the same transaction (pipelining the chunks).
	opNewAdBatch op = 44 // [txnID][n i32]{[key][adText]} -> [nReject i32]{[index i32][errMsg]}

	// Server-side GROUP BY where a group column may be time-bucketed: like opAggregate
	// but each group column carries a bucket width (seconds; 0 = raw value). A column
	// with width > 0 groups by floor(number(attr)/width)*width, dropping rows whose
	// attribute is not numeric. Lets the server bucket a time series so only the grouped
	// rows cross the wire.
	opAggregateBucketed op = 45 // [table][constraint][nGroup]{[attr][width u64]}[nAgg]{[func u8][arg]} -> stream of [group...][agg...]

	// External-sink exporter registry (see db/exporter.go). Create/Drop/Get and the state
	// ops are DAEMON-only (config/state may hold broker credentials); List returns only
	// name+kind so it is safe for unprivileged visibility.
	opCreateExporter   op = 46 // [json db.ExporterDef] -> status; DAEMON-only; mutating
	opDropExporter     op = 47 // [name] -> status; DAEMON-only; mutating
	opListExporters    op = 48 // -> [n i32]{[name][kind]}
	opGetExporter      op = 49 // [name] -> [found u8]([json db.ExporterDef]); DAEMON-only
	opPutExporterState op = 50 // [name][blob] -> status; DAEMON-only; mutating
	opGetExporterState op = 51 // [name] -> [found u8]([blob]); DAEMON-only

	// opQueryRawWire streams matching ads as WIRE-FORM ROWS -- self-contained
	// inline-names subset ads assembled by slice copies at the store (see
	// collections.ScanRawWire) -- batched many rows per frame, so a large result
	// costs ~payload/WireBatchBudget frames instead of one frame per ad and the
	// old-ClassAd render happens once, at the consumer's client edge.
	// [table][limit i32][redact u8][constraint][nattrs i32]{[attr]}
	//   -> stream of [nRows i32]{[len u32][row bytes]}, then stStreamEnd.
	// redact requests source-side private-attribute stripping even on a
	// privileged connection; an unprivileged connection is always redacted.
	opQueryRawWire op = 52

	// opArchiveAggregate is a server-side GROUP BY over a history table: like opAggregate
	// but against an archive, so a COUNT/SUM/AVG/MIN/MAX over ~200k history rows reduces on
	// the server (using the archive's zone-map pruning) and only the grouped rows cross the
	// wire, instead of the client fetching and counting every matched ad.
	opArchiveAggregate op = 53 // [name][constraint][nGroup]{[attr]}[nAgg]{[func u8][arg]} -> stream of [group...][agg...]

	// opQueryKeys streams the storage KEYS of the rows matching a constraint (not their ads), so a
	// caller can address matched rows for UPDATE/DELETE by their real db key regardless of whether
	// the ad carries a self-reported key attribute. Read-only.
	opQueryKeys op = 54 // [table][constraint] -> stream of [key]

	// opAggregateFiltered and opArchiveAggregateFiltered are opAggregateBucketed and
	// opArchiveAggregate with a per-aggregate FILTER expression appended to each spec
	// (SQL's `COUNT(*) FILTER (WHERE ...)`; see db.AggSpec.Filter).
	//
	// They are separate opcodes rather than an extra field on the existing ones because a
	// server too old to know about filters would read the existing frame, ignore the
	// trailing filter strings, and answer with UNFILTERED counts -- wrong data reported as
	// success. An unknown opcode is refused as a bad request instead, which the client
	// surfaces as ErrFilteredAggregateUnsupported. A client only sends these when some spec
	// actually carries a filter, so every existing query is byte-identical on the wire.
	// Both carry BOTH extensions the base opcodes lack: a per-group bucket width and a
	// per-aggregate filter. They are the "everything" form of their respective aggregate, so
	// bucketing and filtering compose in one request rather than needing an opcode per
	// combination. A client sends one only when some group column carries a width or some
	// spec carries a filter, so every query expressible on the base opcode stays
	// byte-identical on the wire.
	opAggregateFiltered        op = 55 // [table][constraint][nGroup]{[attr][width u64]}[nAgg]{[func u8][arg][filter]}
	opArchiveAggregateFiltered op = 56 // [name][constraint][nGroup]{[attr][width u64]}[nAgg]{[func u8][arg][filter]}

	// Transaction-scoped reads. Unlike opQuery and opQueryKeys -- which carry no
	// transaction id and read the committed store -- these run through an open
	// transaction, so they see its uncommitted writes (read-your-writes). Neither
	// carries a [table]: the transaction is already bound to one by opBegin.
	//
	// Separate opcodes rather than an extra field on the existing ops, so a client
	// that speaks them fails cleanly (stBadReq -> ErrTxnReadUnsupported) against a
	// server that does not, instead of the server misparsing a longer frame.
	opTxnQuery     op = 57 // [txnID u64][limit i32][constraint] -> stream of [adText]
	opTxnQueryKeys op = 58 // [txnID u64][constraint] -> stream of [key]

	// opQueryRawProjRefs is opQueryRawProj whose projection also carries the attributes
	// the projected expressions reference, so each returned ad EVALUATES self-contained.
	// Same request shape; a separate opcode because the two have genuinely different
	// contracts -- opQueryRawProj reproduces HTCondor's projection protocol (exactly the
	// requested attributes), which a relay depends on, while a client that evaluates what
	// it receives needs the references. Separate rather than a flag so an older server
	// rejects it cleanly instead of misparsing a longer frame.
	opQueryRawProjRefs op = 59 // [table][limit i32][constraint][nattrs i32]{[attr]} -> stream of [oldClassAdText]

	// opWatchWire is opWatch with each event's ad in WIRE FORM instead of ClassAd text,
	// so a change feed's consumers decode rather than parse (see watchwire.go). Private
	// attributes are dropped for an unprivileged connection exactly as the text watch
	// drops them.
	// [table][cursor] -> stream of [kind u8][key][wire ad][cursor]; opWatchStop ends it.
	opWatchWire op = 60

	// opQueryRawProjRefsStats is opQueryRawProjRefs that also streams a scan-stats trailer
	// (stStreamStats) just before stStreamEnd, for EXPLAIN ANALYZE. Separate opcode rather than a
	// flag so an older server rejects it cleanly (the client falls back to opQueryRawProjRefs and
	// simply reports no server-side breakdown). Same request frame as opQueryRawProjRefs.
	opQueryRawProjRefsStats op = 61

	// opTopK returns the k rows matching constraint ordered by orderAttr -- the largest k when
	// desc, the smallest k otherwise -- each projected to the requested attributes, rendered to
	// old-ClassAd text and streamed best-first. It is the wire form of db.DB/ArchiveTable.TopK:
	// ORDER BY <orderAttr> {DESC|ASC} LIMIT k done server-side, so only k rows cross the wire
	// instead of the whole match set sorted at the far end. Separate opcode (not a flag on a
	// projection op) so an older server rejects it as a bad request and the client falls back to
	// fetch-and-sort.
	// [table][constraint][orderAttr][desc u8][k i32][nattrs i32]{[attr]} -> stream of [oldClassAdText]
	opTopK op = 62

	// opTopKStats is opTopK that also streams a scan-stats trailer (stStreamStats) for the cutoff
	// scan just before stStreamEnd, for EXPLAIN ANALYZE -- so a top-K query is no longer invisible to
	// the diagnostic. Separate opcode rather than a flag so an older server rejects it cleanly and the
	// client falls back to opTopK (rows, no breakdown). Same request frame as opTopK.
	opTopKStats op = 63

	// opQueryRawProjSeq is opQueryRawProj resumed from a cursor: the server yields at most
	// limit matching ads AFTER the cursor position, in the store's commit-sequence order, and
	// closes with a cursor trailer (stStreamCursor) saying where to continue and whether
	// anything remains. It is the wire form of db.DB.QueryRawProjectedFromSeq.
	//
	// The cursor is (shard, snapshot, seq, key) because the order is per shard -- a shard is
	// finished before the next is opened and each is frozen at the sequence it had when its
	// first page was taken (see collections.SeqCursor). It names no physical position, so
	// compaction moving records does not disturb it; a cursor whose snapshot the server has
	// since reclaimed is refused with an error prefixed cursorExpiredPrefix before any row.
	//
	// Separate opcode rather than a flag on opQueryRawProj so an older server rejects it as a
	// bad request and the client falls back to an unpaginated read.
	// [table][limit i32][constraint][shard u32][snapshot u64][seq u64][key][nattrs i32]{[attr]}
	//   -> stream of [oldClassAdText], then [stStreamCursor][more u8][shard u32][snapshot u64][seq u64][key]
	opQueryRawProjSeq op = 64

	// opArchiveAggregateStats is opArchiveAggregate that also streams a scan-stats trailer
	// (stStreamStats) just before stStreamEnd, for EXPLAIN ANALYZE of an aggregate over a history
	// table. The stats reflect the scan the aggregate ran; in particular a large RecordsReassembled
	// marks the slow path an aggregate takes over an attribute the columnar accelerator does not
	// cover (the columnar fast paths do not reassemble and leave the counts zero). It carries the
	// EXTENDED request frame (bucket widths + per-aggregate filters), a superset, so one opcode
	// serves any aggregate shape. Separate opcode rather than a flag so an older server rejects it
	// cleanly and the client falls back to opArchiveAggregate (rows, no breakdown).
	opArchiveAggregateStats op = 65

	// opQueryRawWireOpts is opQueryRawWire carrying a FLAGS word, so the wire-row family
	// stops spending an opcode per request option. Its frame is opQueryRawWire's with
	// [flags u32] inserted after the limit:
	// [table][limit i32][flags u32][redact u8][constraint][nattrs i32]{[attr]}
	//
	// Flags rather than more opcodes because the options are orthogonal and the opcode
	// space was multiplying through them: the text family already spends four opcodes on
	// the product of {refs} x {stats} x {cursor}, and sparsely -- RefsStats exists, plain
	// ProjStats does not. The two options the wire family is still missing (a stats
	// trailer, cursor pagination) become bits here instead of opcodes 68 and 69.
	//
	// The safety that a separate opcode buys is kept, because it never came from the
	// opcode: it came from the server REFUSING what it does not understand. A server that
	// rejects an unknown BIT with stBadReq, before any row, is exactly as safe as one
	// rejecting an unknown opcode -- see wireFlagsKnown, which is the whole contract. A
	// flag the server quietly ignored would be the dangerous shape, serving rows that
	// silently lack the closure.
	//
	// opQueryRawWire (52) stays as it is, frame unchanged: it is deployed, and an old
	// client must keep reaching it.
	opQueryRawWireOpts op = 67

	// opQueryStats returns the server's aggregated query report (see QueryStatsReport):
	// every served query bucketed by its SHAPE -- opcode, table, constraint fingerprint
	// and whether a LIMIT was sent -- ranked by total time, each bucket carrying the
	// slowest actual instances as exemplars.
	//
	// The shapes carry no user data and are returned to any peer that may read. The
	// exemplars carry real constraint text and the requesting identity, so the server
	// includes them only on a DAEMON-authorized connection; reset is refused without
	// ADMINISTRATOR or DAEMON (it would let any reader erase the evidence).
	// [table ("" = all)][reset u8] -> [json QueryStatsReport]
	opQueryStats op = 66

	// opAttrTypes profiles what a table's attributes HOLD: per attribute, the classes of
	// value it carried across a sample and the exact bounds of the numeric ones (see
	// db.AttrTypeProfile). It is what a consumer that must publish one declared type per
	// attribute -- an Arrow schema, a catalog -- reads to decide those types.
	//
	// READ-level and non-mutating, deliberately, and each of those is a correction to an
	// easier answer:
	//
	//   - It is NOT one of the schema.* admin actions, even though it belongs to that
	//     family by subject. opAdmin is in isMutating(), so a read-only connection cannot
	//     reach it at all, and every action requires ADMINISTRATOR or DAEMON -- which would
	//     make the measurement unavailable on history, the table whose attribute variety
	//     most needs measuring. That is the same trap schemaScanTable was introduced to
	//     fix for schema.rebuild.
	//   - It samples and classifies. It writes nothing, so a read-only connection is not
	//     refused.
	//
	// PRIVACY: a profile reports no values, but it does report numeric BOUNDS, and a bound
	// on a private attribute discloses plenty -- min/max of a secret is not a secret kept.
	// So private attributes are omitted entirely unless the connection may see them.
	// Omitted rather than reported-with-bounds-elided, because which attributes are private
	// is already public (it is configured), so their absence leaks nothing while their
	// bounds would.
	//
	// EVALUATED CLASSES are an option on the flags word (attrFlagEvaluate), not the default.
	// Without it the report describes what the records STORE, which is what a consumer
	// relaying the stored form needs and is wrong for one that evaluates first: an attribute
	// a pool keeps as an expression reads as "expr" and gets no declared type, although it
	// evaluates to the same scalar kind in every ad. With it, each profile carries a second
	// set of counts over the values those cells evaluate to. It costs more -- an expression
	// is evaluated against its record rather than classified from one node -- so it is asked
	// for. The privacy rule above extends to it at the SOURCE rather than here: an
	// expression's references are resolved with private attributes withheld and, for an
	// unprivileged connection, with no key for sealed ones, so a bound cannot arrive under
	// an attribute name this filter has no reason to suspect.
	//
	// The flags word is new, so a server that predates it reads the request without it and
	// answers with stored classes only. FeatEvalTypes is what tells a client which it will
	// get, and a reply whose profiles carry no evaluated counts is the other answer.
	// [table][sampleMax i32][flags i32] -> [json AttrTypeReport]
	opAttrTypes op = 68

	// opJoin joins two tables inside the store and streams the joined rows.
	//
	// A joined row is a ClassAd whose members are the two sides under their aliases, so the
	// ON condition and the residual WHERE are ordinary ClassAd expressions over one ad and
	// cross the wire as their own text. The server compiles and evaluates them; it does not
	// learn a SQL dialect.
	//
	// The CALLER supplies the plan -- which conjuncts went to which side, which equalities
	// drive the hash -- because that splitting is settled and identical wherever it runs,
	// and re-deriving it here would be a second implementation of the same rules. What the
	// opcode buys is that only the JOINED rows cross: a client join must fetch both sides
	// whole and pair them at the far end, which measures a flat ~2.2x on a narrow projection
	// and ~4.2x unprojected, before any network. It also holds one side instead of two.
	//
	// Limits are the server's own and a request can only ask for less, so a caller cannot
	// ask a daemon to hold or produce an unbounded amount. A limit met part way through is
	// reported as an stErr AFTER the rows already sent, which the streaming client surfaces
	// as an error on a partial result -- a truncated join must not read as a complete one.
	//
	// Separate opcode (not a flag on a query op) so an older server rejects it as a bad
	// request and the client falls back to joining the two sides itself.
	// [kind u8][limit i32][maxHash i32][maxPairs i32][maxRows i32]
	//   [lTable][lAlias][lConstraint][lNAttrs i32]{[attr]}
	//   [rTable][rAlias][rConstraint][rNAttrs i32]{[attr]}
	//   [nCond i32]{[expr]}[nPost i32]{[expr]}[nEqui i32]{[left][right]}[stats u8]
	//     -> stream of [adText], then a stStreamJoinStats trailer when stats asked for one
	//
	// The stats byte is trailing and optional: a client that shipped before it sends a
	// shorter frame, which readJoinRequest reads unchanged. It asks the server to say how it
	// ran the join -- which access path, and why -- and costs one frame per query.
	opJoin op = 69

	// opQueryValues streams matching records as TYPED, EVALUATED value batches, column-major
	// and aligned with the requested attributes -- see values.go for the frame and for why a
	// column is a kind, a validity bitmap and an exceptions list.
	//
	// It is the only read op that does not relay the stored form. The text projections render
	// each record to ClassAd source for the consumer to parse back, and the wire-row ops ship
	// the stored nodes for the consumer to decode and evaluate; both put the work of turning
	// storage into values on the far side. A consumer that wants columns pays for a relay it
	// did not ask for, and the render and the reparse together are the large majority of what
	// such a read costs.
	//
	// [table][limit i32][flags u32][redact u8][constraint][nattrs i32]{[attr]}
	//   -> stream of [nrows i32][ncols i32]{column}
	//
	// The flags word is reserved and currently empty; an unknown bit is REFUSED, for the same
	// reason the wire-row ops refuse one.
	opQueryValues op = 70

	// opJoinWire is opJoin with its rows in WIRE FORM, batched many per frame: the request
	// frame is opJoin's with a redact byte appended, and the reply is
	//   -> stream of [nRows i32]{[len u32][row bytes]}, then stStreamEnd
	// exactly as opQueryRawWire's is.
	//
	// Two costs it removes, measured on a history-to-epoch_history join of 8000 rows. The
	// server renders every joined row to old-ClassAd text (350,978 allocations) and the
	// consumer parses it back (536,132) -- together about twice what the join itself costs,
	// and neither depends on the transport. And opJoin sends ONE FRAME PER ROW, which a
	// batched reply turns into a frame per 64KB.
	//
	// It does NOT ship fewer bytes, and is not meant to. A joined row carries both sides, so
	// an expanding join repeats the left ad once per output row; that is structural, the
	// crossover sits where the join stops being selective, and no encoding moves it because
	// an encoding scales both arms alike.
	//
	// redact withholds each side's private attributes, which the text reply does in its
	// render. The join still runs over the FULL rows: redacting before the condition would
	// make which rows match depend on who asked.
	opJoinWire op = 71

	// opJoinChain is opJoin over a CHAIN of tables rather than a pair: the FROM side, then
	// one step per table folded in after it, each with its own kind, ON terms and
	// equalities.
	//
	// Separate from opJoin rather than a longer opJoin, because opJoin's body is two sides
	// and an older server reading a third would not find one. The prefix is shared through
	// the FROM side, which is what lets one encoder and one decoder serve both -- two
	// spellings of the same plan drifting apart is the failure that property prevents.
	//
	// The kind byte is written and ignored: a chain's kinds are per step, and the byte stays
	// only so the prefix is the same bytes in the same order as opJoin's.
	// [kind u8][limit i32][maxHash i32][maxPairs i32][maxRows i32]
	//   [fromTable][fromAlias][fromConstraint][fromNAttrs i32]{[attr]}
	//   [nPost i32]{[expr]}
	//   [nSteps i32]{[kind u8][table][alias][constraint][nAttrs i32]{[attr]}
	//                [nCond i32]{[expr]}[nEqui i32]{[rowHalf][tableHalf]}}[stats u8]
	//     -> stream of [adText], then a stStreamJoinStats trailer when stats asked for one
	//
	// The two halves of an equality are in DIFFERENT scopes, and the wire carries them that
	// way: the table half is a bare path over the step's own table, and the row half is
	// written over the accumulated row, so past the first step it is qualified by an alias.
	opJoinChain op = 72

	// opJoinChainWire is opJoinChain with its rows in WIRE FORM, batched many per frame:
	// the request frame is opJoinChain's with a redact byte appended (then the optional
	// stats byte, which follows the redact byte on both wire opcodes), and the reply is
	// opJoinWire's.
	opJoinChainWire op = 73

	// opAggregateNamed and opArchiveAggregateNamed are the extended aggregate opcodes with
	// an aggregate NAME appended to each spec, which is what lets a user-defined aggregate
	// (db.RegisterAggregate, named in a spec as db.AggUser plus db.AggSpec.UserFunc) cross
	// the wire at all.
	//
	// Until these, it could not. Every aggregate on the wire was a function selector and an
	// argument, with nowhere to put the name, so a spec asking for p95 arrived saying only
	// "the selector past MAX, over Cpus" -- missing the one field identifying WHICH
	// aggregate was meant. Both ends refused it rather than guess.
	//
	// They are separate opcodes for the reason the *Filtered pair are: the selector is a
	// u8, so a server that does not know this extension decodes the frame happily, fails to
	// match the unknown function, and answers that column "undefined". That is a different
	// aggregate reported as success. An opcode a server does not know is refused as a bad
	// request instead, before any row, which the client surfaces as
	// ErrNamedAggregateUnsupported. A client sends one only when some spec actually names a
	// user-defined aggregate, so every query expressible on the older opcodes stays
	// byte-identical on the wire.
	//
	// The name is carried per spec rather than once per request because a request mixes
	// them freely -- COUNT(*) beside p95(Cpus) beside p99(Cpus) -- and it is empty for
	// every built-in, which costs those four bytes and keeps one decoder for the tail.
	//
	// An unknown name FAILS the query (db.ErrNoSuchAggregate, tagged so errors.Is reaches
	// it through the *ServerError). It is deliberately not answered as undefined: a caller
	// that asked for p95 and got a column of undefined has been answered wrongly, where one
	// that got an error knows what happened.
	//
	// The archive form carries a trailing stats byte so the EXPLAIN ANALYZE variant does
	// not need an opcode of its own -- the opcode space was already multiplying through the
	// product of the aggregate options (see opQueryRawWireOpts), and what makes a new
	// capability safe is the server refusing what it does not understand, which the new
	// opcode already provides for everything inside the frame. It is trailing, not leading,
	// so the frame's prefix is byte-for-byte the archive aggregate prefix every other
	// archive opcode writes.
	// [table][constraint][nGroup]{[attr][width u64]}[nAgg]{[func u8][arg][filter][name]}
	opAggregateNamed op = 74
	// [name][constraint][nGroup]{[attr][width u64]}[nAgg]{[func u8][arg][filter][name]}[stats u8]
	opArchiveAggregateNamed op = 75

	// opJoinExplain reports how a join WOULD run, reading no records: which side is
	// streamed and why, what each orientation was priced at, how each side's own
	// constraint would be read, and whether each step's table could be narrowed through
	// an index.
	//
	// Every one of those decisions was already being made and recorded, and none of them
	// crossed the wire -- so a join that quietly stopped using an index was
	// indistinguishable from one that never had an index to use. This is what `.explain`
	// is for a constraint query (opExplain), for a join.
	//
	// The request body is opJoin's, byte for byte, and opJoinChainExplain's is
	// opJoinChain's. Two opcodes rather than one with a flag, because the body layouts
	// differ and the SPELLING is part of the question: a two-table join and a chain are
	// planned by different rules, so an explain that silently normalized one into the
	// other would describe a plan the real join would not run.
	// [opJoin body] -> [json db.JoinExplain]
	opJoinExplain op = 76
	// [opJoinChain body] -> [json db.JoinExplain]
	opJoinChainExplain op = 77

	// opAggregateTyped and opArchiveAggregateTyped are the Named pair with one change, in
	// the REPLY: each group cell is a tagged VALUE (appendExcValue) where the others write
	// the group's rendered text. The aggregate cells are unchanged.
	//
	// A pair rather than a flag on the existing opcodes, because an older server reading a
	// frame it was not built for does not ignore the extra -- it misparses it. And a pair
	// rather than four, because the Named frame is the widest of them: a request that
	// neither filters nor names rides it with empty filters and names, which costs two
	// bytes per spec and spares the protocol two more opcodes that differ in nothing but
	// their reply.
	//
	// The request bodies are byte-for-byte the Named ones, so the server parses them with
	// the same reader and only the writer branches.
	// [table][constraint][nGroup]{[attr][width u64]}[nAgg]{[func u8][arg][filter][name]}
	opAggregateTyped op = 78
	// [name][constraint][nGroup]{[attr][width u64]}[nAgg]{[func u8][arg][filter][name]}[stats u8]
	opArchiveAggregateTyped op = 79

	// opJoinAgg is a GROUP BY over a join's rows, reduced in the store: the join opcodes'
	// plan followed by the reduction, answered with one row per GROUP.
	//
	// It is the only form of the join whose reply does not scale with the join's row count,
	// and the reason it exists is that every network caller was obliged to do the reduction
	// itself -- which means taking the rows. Over a jobs/history join the grouped reply is
	// between 244x and 3754x smaller than the rows it reduces, and the ratio doubles with
	// every doubling of the join's expansion, because the numerator scales with joined rows
	// and the denominator does not.
	//
	// REDUCED SERVER-SIDE ONLY. There is no partial-reduction form in which the server
	// sends per-group partials for the client to merge, and that is not a simplification
	// deferred: it does not help the queries this is for. A caller whose grouping key is the
	// ENTITY -- one group per job -- gets one partial per job, which is one row per job,
	// which is the row stream again. And AVG and COUNT(DISTINCT) do not combine from
	// partials without each becoming a different thing on the wire than it is in the API.
	//
	// THE REPLY BATCHES GROUPS MANY PER FRAME, like opJoinWire and unlike the single-table
	// aggregate opcodes, which send one frame per group. One frame per group is affordable
	// when a hundred thousand groups is a query gone wrong; it is not affordable here, where
	// one group per job is the point and a caller may legitimately ask for a million.
	//
	// THE BODY LAYOUT IS NAMED BY A LEADING BYTE rather than by the opcode. opJoin and
	// opJoinChain are two opcodes because opJoin shipped before chains existed and its body
	// is two sides, so an older server reading a third would not find one. This opcode ships
	// knowing about both, so there is no older peer whose frame it would be changing, and a
	// chain is a flag rather than opcode 81. A server built without chains still refuses a
	// chain body, and a client still asks FeatJoinChain before sending one.
	//
	// The reduction's own caps ride in the frame: a cap on the groups the answer may carry
	// and a cap on a list-valued aggregate's list. The second is why a list-valued aggregate
	// is reachable through this opcode and no other -- an aggregate that returns the matched
	// values needs somewhere to say how many of them, and none of the older aggregate frames
	// has a field for it (see db.AggList).
	//
	// [chain u8][join plan: opJoin's body, or opJoinChain's when chain]
	//   [maxGroups i32][maxListValues i32]
	//   [nGroup i32]{[attr][width u64]}[nAgg i32]{[func u8][arg][filter][name]}[stats u8]
	//     -> stream of [nRows i32]{[flags u8][group cell]xnGroup[agg cell]xnAgg
	//                              (flags&1: [nElided i32]{[aggIdx i32][elided i32]})}
	//        then a stStreamJoinStats trailer when stats asked for one, then stStreamEnd
	//
	// The group cells are tagged VALUES, as opAggregateTyped's are: there is no older peer
	// to send the rendered text to, so the reply that needs no parse-back is the only one.
	opJoinAgg op = 80

	// opJoinBand, opJoinBandWire and opJoinBandExplain are opJoin, opJoinWire and
	// opJoinExplain over a plan carrying BANDS -- ordered windows over one attribute of a
	// folded side (db.JoinBand), which is how a range join gets an algorithm instead of a
	// nested loop.
	//
	// SEPARATE OPCODES RATHER THAN A LONGER BODY, because a band cannot be allowed to go
	// missing. It is a conjunct of the match: drop it and the rows outside the window pair
	// anyway, so the answer has MORE rows than were asked for and nothing says so. A server
	// built before bands would read appended band bytes as the next part of the frame, which
	// is why the stats byte could be appended to opJoin and this cannot -- the stats byte
	// changes what is reported, a band changes what matches.
	//
	// THREE OPCODES, NOT SIX. Each carries a leading LAYOUT byte naming its body, for
	// opJoinAgg's reason: these ship knowing about both the pair and the chain spelling, so
	// there is no older peer whose frame a flag would be changing, and the chain is a bit
	// rather than three more opcodes. The byte is a mask -- bit 0 chain, bit 1 band -- and
	// on these opcodes bit 1 must be set, since a plan with no band belongs on the opcode
	// that predates them. An unknown bit is REFUSED.
	//
	// The reduce funnel needs no opcode: opJoinAgg already leads with this byte and already
	// refuses a value it does not know, so bands reach it as two new values of a field that
	// is there.
	//
	// [layout u8][join plan: opJoin's body, or opJoinChain's when bit 0, each with
	//            [nBand i32]{[attr][lo][hi][ends u8]} after the equalities it belongs to]
	//   [stats u8]
	//     -> stream of [adText], then a stStreamJoinStats trailer when stats asked for one
	//
	// ends is a mask of the window's OPEN ends -- bit 0 lo, bit 1 hi -- rather than two
	// bytes, because the pair is one fact about the window and splitting it invites a frame
	// carrying half of it.
	opJoinBand op = 81
	// opJoinBandWire is opJoinBand with its rows in WIRE FORM, batched many per frame: the
	// body is opJoinBand's with a redact byte appended before the stats byte, exactly as
	// opJoinWire's is opJoin's, and the reply is opJoinWire's.
	opJoinBandWire op = 82
	// opJoinBandExplain reports how a banded join WOULD run, reading no records. The body is
	// opJoinBand's without the stats byte -- a plan that runs nothing has no statistics --
	// and the reply is opJoinExplain's.
	//
	// It is the only way to find out whether a band ENGAGED: a band narrows a step that has
	// no equality, so a plan carrying both answers the same rows by hashing, and
	// JoinStepExplain.Banded is what distinguishes the two.
	//
	// [opJoinBand body without the stats byte] -> [json db.JoinExplain]
	opJoinBandExplain op = 83

	// A table's PRIMARY KEY: the attributes whose values derive a row's storage key.
	//
	// The store has always had a storage key per ad; what it never had was a statement of
	// how a row's CONTENTS determine one. A writer that knows each row's identity supplies
	// the key itself and needs none of this. A writer DERIVING rows from a query -- which
	// is what opInsertSelect is -- has no such knowledge, and the convention it would
	// otherwise borrow (an attribute named "Key") is a client-side setting this server is
	// never told. So the rule is declared on the table and read from it here.
	opPrimaryKey    op = 84 // [table] -> [nCols i32]{[col]}
	opSetPrimaryKey op = 85 // [table][nCols i32]{[col]} -> status; mutating

	// opInsertSelect reduces one table and writes the result into another, server-side.
	//
	// The reply is a COUNT and nothing else, which is the whole reason it exists: the
	// reduction already happens on the server, so a client composing a SELECT with a batch
	// of writes moves the entire result out and back for no purpose. Each written row's key
	// comes from the TARGET's declared primary key, so re-running a roll-up replaces its own
	// previous rows instead of accumulating copies.
	//
	// The request body is the NAMED aggregate frame (so readAggSpecs parses it unchanged),
	// bracketed by the two table names and followed by the target attribute names -- one per
	// group column then one per aggregate. The names are carried because a SQL column header
	// is not an attribute name: COUNT(*) is a legal header and cannot be an attribute.
	// [target][source][constraint][nGroup i32]{[attr][width u64]}[nAgg i32]{[func u8][arg][filter][name]}[nNames i32]{[name]} -> [count u64]; mutating
	opInsertSelect op = 86

	// opInsertRows copies rows from one table into another, server-side: INSERT ... SELECT
	// with no GROUP BY.
	//
	// Separate from opInsertSelect because the two bound differently, not because the
	// request differs by a flag. A roll-up's result is one row per group and a copy's is one
	// row per source row, so this one is the one that can be asked to hold an entire table;
	// it streams and refuses past a budget, where the roll-up simply materialises.
	//
	// nCols 0 means SELECT *: copy each ad whole, every attribute under its own name.
	// Otherwise each pair is a source attribute and the target attribute it is written
	// under, which is how a projection renames.
	// [target][source][constraint][nCols i32]{[attr][name]} -> [count u64]; mutating
	opInsertRows op = 87

	// opTopKRows returns the K best rows of EACH GROUP -- what a ranking window asks for,
	// ROW_NUMBER() OVER (PARTITION BY Owner ORDER BY QDate DESC) with a QUALIFY -- done at
	// the store, so only the rows that survive the ranking cross the wire. A client doing it
	// itself takes every matching row and ranks them: over 100 owners holding a thousand jobs
	// each that is 100,000 rows to keep 500.
	//
	// The rows come back in WIRE FORM, as opJoinWire's do and for the same reason: the server
	// would otherwise render every one to old-ClassAd text and the consumer parse it back,
	// which is most of what such a read costs and neither half depends on the transport.
	//
	// THE ORDERING IS A LIST OF TERMS, because "the top K" is only a well-defined SET of rows
	// when the ordering is total over them. Where it ties across the K-th place, which rows
	// come back is a choice, and the server makes a different one than a client sorting the
	// same rows does. A caller that needs the answer determined sends an ordering that cannot
	// tie; a caller that does not care sends one term.
	//
	// Group columns are not bucketed here. Rounding is what makes two distinct values one
	// group, and the rung behind this cannot do it from the stored bytes; a bucketed grouping
	// goes through the aggregate opcodes, which can.
	//
	// [table][constraint][redact u8][nGroup i32]{[attr]}[nOrder i32]{[attr][desc u8]}[k i32][nAttrs i32]{[attr]}
	//   -> stream of [nItems i32]{[kind u8] ...}, then stStreamEnd
	//
	// An item is either a GROUP header (kind topKItemGroup, followed by
	// [nGroupVals i32]{tagged value}) or a ROW (kind topKItemRow, followed by [len u32][wire
	// ad]). Items arrive in order and a group's rows follow its header, so a group whose rows
	// do not fit one frame simply CONTINUES in the next with no header repeated -- which is
	// what keeps a frame inside MaxMessageSize however large K is, where one frame per group
	// would not.
	opTopKRows op = 88

	// opCancel stops a stream this client no longer wants: the server cancels the named
	// request's context and ends its stream with one stStreamEnd and no error. It has no reply
	// of its own, and a target that is unknown or already finished is ignored.
	//
	//   [targetReqID u64] -> nothing
	//
	// The frame carries its own request id, which the client never registers, so nothing that
	// comes back under it reaches a caller. Sent only to a server advertising FeatStreamCancel.
	// See cancel.go.
	opCancel op = 89

	// opAggregateGroupExpr and opArchiveAggregateGroupExpr are the Typed pair whose group
	// columns may group by an EXPRESSION (db.GroupCol.Expr): each group entry carries the
	// expression after its width, empty for a column grouped by attribute. A new pair rather
	// than a wider Typed frame, because an older server misparses the extra field, and one that
	// read only the attribute would group every row under an undefined key and call it success.
	//
	// [table][constraint][nGroup]{[attr][width u64][expr]}[nAgg]{[func u8][arg][filter][name]}
	opAggregateGroupExpr op = 90
	// [name][constraint][nGroup]{[attr][width u64][expr]}[nAgg]{[func u8][arg][filter][name]}[stats u8]
	opArchiveAggregateGroupExpr op = 91

	// opAggregateExpr, opArchiveAggregateExpr and opInsertSelectExpr are the GroupExpr frames
	// (and the INSERT ... SELECT frame with each group's expression) whose aggregate specs also
	// carry an ARGUMENT expression (db.AggSpec.Expr) and a parameter count. A new trio for the
	// reason the GroupExpr pair is new: an older server would misparse the wider spec, or read
	// Arg alone and aggregate a different value.
	//
	// [table][constraint][nGroup]{[attr][width u64][expr]}[nAgg]{[func u8][arg][filter][name][expr][nParam u8]{[f64]}}
	opAggregateExpr op = 92
	// [name][constraint][nGroup]{[attr][width u64][expr]}[nAgg]{...as opAggregateExpr...}[stats u8]
	opArchiveAggregateExpr op = 93
	// [target][source][constraint][nGroup]{[attr][width u64][expr]}[nAgg]{...as opAggregateExpr...}[nNames]{[name]}
	opInsertSelectExpr op = 94

	// The wire-form writes (FeatWireWrites): the ad in each is a self-contained wire record
	// (wire.EncodeInline) rather than old-ClassAd text, which cannot hold every value -- a string
	// holding a newline, for one. Each is its text counterpart's frame with the text replaced.
	//
	// [name][wireAd] -> status; mutating
	opArchiveAppendWire op = 95
	// [txnID][key][wireAd] -> status; mutating
	opNewAdWire op = 96
	// [txnID][n i32]{[key][wireAd]} -> [nReject i32]{[index i32][errMsg]}; mutating
	opNewAdBatchWire op = 97

	// Acting identities (FeatActingUser; see acting.go).
	//
	// [user] -> status. Sets the connection's acting identity; an empty user clears it.
	opSetRole op = 98
	// [user][op u8][body] -> the inner request's response. Runs one request as user.
	opAs op = 99
)

// joinLayout names a join request body: which spelling it uses, and whether it carries
// bands. It rides as the leading byte of every opcode that accepts more than one layout.
//
// A mask rather than an enumeration so the two questions stay independent -- a chain may or
// may not carry bands, and both combinations are plans a caller writes.
type joinLayout uint8

const (
	// layoutChain is the chain spelling: the FROM side then one step per table folded in.
	// Clear means the two-table spelling.
	layoutChain joinLayout = 1 << 0
	// layoutBand means each side or step carries its bands after its equalities.
	layoutBand joinLayout = 1 << 1
	// maxJoinLayout is every bit this build defines. A byte above it names a layout from a
	// newer peer, and the only safe answer to one is to refuse: the bytes that follow are
	// not the body this build knows how to read.
	maxJoinLayout = layoutChain | layoutBand
)

func (l joinLayout) chain() bool { return l&layoutChain != 0 }
func (l joinLayout) band() bool  { return l&layoutBand != 0 }

// readJoinLayout reads the leading layout byte, refusing one this build does not define.
//
// want is the bits the opcode REQUIRES: the band opcodes pass layoutBand, because a plan
// without one belongs on the opcode that predates them and accepting it here would give the
// same plan two spellings on the wire.
func readJoinLayout(r *reader, want joinLayout) (joinLayout, bool) {
	b := joinLayout(r.u8())
	if r.err != nil || b > maxJoinLayout || b&want != want {
		return 0, false
	}
	return b, true
}

// joinOpLayout is the layout an opcode's body always has, for the opcodes whose NAME is the
// layout. It is the one place those are told apart, so the encoder and the decoder cannot
// disagree about which they are looking at.
//
// The opcodes that accept more than one layout are not here; they lead with the byte instead,
// and joinOpLeadsWithLayout names them.
func joinOpLayout(o op) joinLayout {
	if o == opJoinChain || o == opJoinChainWire || o == opJoinChainExplain {
		return layoutChain
	}
	return 0
}

// joinOpLeadsWithLayout reports whether an opcode's body begins with a layout byte.
//
// opJoinAgg is absent deliberately: it leads with the byte too, but its plan is a part of a
// larger body that it reads and writes itself, so it never reaches the helpers that consult
// this.
func joinOpLeadsWithLayout(o op) bool {
	return o == opJoinBand || o == opJoinBandWire || o == opJoinBandExplain
}

// putScanStats appends a ScanStats trailer: counts as int32 (each well under 2^31 for any real
// scan) -- the seven scan counts, then the four index-probe counts, then the answering tier, then
// the segments an ordered top-K walk skipped. readScanStats reverses it.
//
// The trailer grows by APPEND ONLY, never by renumbering: it rides in its own length-delimited
// frame, so a reader that stops early simply drops the bytes it does not know with the frame, and
// readScanStats guards each appended block on what is left to read. A field that does not apply to
// an op -- the index-probe counts for one that probes no index, the tier for one that does not fan
// out -- is sent as zero, which is why the zero value of each has to mean "not reported" rather
// than a measurement.
func putScanStats(b []byte, s collections.ScanStats) []byte {
	for _, v := range [...]int{
		s.SegmentsTotal, s.SegmentsPruned, s.SegmentsScanned,
		s.RecordsVisited, s.RecordsColumnDecided, s.RecordsReassembled, s.RowsMatched,
		s.SegmentsIndexed, s.SegmentsIndexSkipped, s.SegmentsUnindexed, s.IndexCandidates,
		int(s.Tier),
		s.SegmentsOrderSkipped,
		s.ExprBlocksVector, s.ExprBlocksRecord, s.ExprRecordExceptions, s.ExprRowRecords,
	} {
		b = putI32(b, int32(v))
	}
	return b
}

// readScanStats decodes a ScanStats trailer written by putScanStats. A server older than the
// index-probe counts sends only the first seven, and those are all it fills; an older client
// reads the first seven of a newer trailer and ignores the rest. The tier appended after them
// reads the same way: a server that does not send one leaves TierUnreported -- "did not say" --
// rather than a tier it never reported, which is the whole reason that is the zero value.
func readScanStats(r *reader) collections.ScanStats {
	s := collections.ScanStats{
		SegmentsTotal:        int(r.i32()),
		SegmentsPruned:       int(r.i32()),
		SegmentsScanned:      int(r.i32()),
		RecordsVisited:       int(r.i32()),
		RecordsColumnDecided: int(r.i32()),
		RecordsReassembled:   int(r.i32()),
		RowsMatched:          int(r.i32()),
	}
	if r.err == nil && len(r.b) >= 16 {
		s.SegmentsIndexed = int(r.i32())
		s.SegmentsIndexSkipped = int(r.i32())
		s.SegmentsUnindexed = int(r.i32())
		s.IndexCandidates = int(r.i32())
	}
	if r.err == nil && len(r.b) >= 4 {
		s.Tier = collections.AggTier(r.i32())
	}
	if r.err == nil && len(r.b) >= 4 {
		s.SegmentsOrderSkipped = int(r.i32())
	}
	if r.err == nil && len(r.b) >= 16 {
		s.ExprBlocksVector = int(r.i32())
		s.ExprBlocksRecord = int(r.i32())
		s.ExprRecordExceptions = int(r.i32())
		s.ExprRowRecords = int(r.i32())
	}
	return s
}

// String names an opcode for diagnostics (e.g. the read-only rejection message).
func (o op) String() string {
	switch o {
	case opBegin:
		return "Begin"
	case opCommit:
		return "Commit"
	case opAbort:
		return "Abort"
	case opNewAd:
		return "NewClassAd"
	case opNewAdBatch:
		return "NewClassAdBatch"
	case opDestroyAd:
		return "DestroyClassAd"
	case opSetAttr:
		return "SetAttribute"
	case opDeleteAttr:
		return "DeleteAttribute"
	case opLookupAd:
		return "LookupClassAd"
	case opLookupAttr:
		return "LookupAttr"
	case opQuery:
		return "Query"
	case opQueryAsOf:
		return "QueryAsOf"
	case opMatchSorted:
		return "MatchSorted"
	case opWatch:
		return "Watch"
	case opWatchWire:
		return "WatchWire"
	case opWatchStop:
		return "WatchStop"
	case opWatchHead:
		return "WatchHead"
	case opOrdered:
		return "Ordered"
	case opAggregate:
		return "Aggregate"
	case opAggregateBucketed:
		return "AggregateBucketed"
	case opDiag:
		return "Diagnostics"
	case opQueryStats:
		return "QueryStats"
	case opExplain:
		return "Explain"
	case opMatchExplain:
		return "MatchExplain"
	case opJoinExplain:
		return "JoinExplain"
	case opJoinChainExplain:
		return "JoinChainExplain"
	case opPrimaryKey:
		return "PrimaryKey"
	case opSetPrimaryKey:
		return "SetPrimaryKey"
	case opInsertSelect:
		return "InsertSelect"
	case opInsertRows:
		return "InsertRows"
	case opAdmin:
		return "Admin"
	case opCreateTable:
		return "CreateTable"
	case opCreateTableMem:
		return "CreateTableInMemory"
	case opTableToMemory:
		return "ConvertTableToMemory"
	case opCreateView:
		return "CreateView"
	case opDropView:
		return "DropView"
	case opListViews:
		return "ListViews"
	case opCreateExporter:
		return "CreateExporter"
	case opDropExporter:
		return "DropExporter"
	case opListExporters:
		return "ListExporters"
	case opGetExporter:
		return "GetExporter"
	case opPutExporterState:
		return "PutExporterState"
	case opGetExporterState:
		return "GetExporterState"
	case opDropTable:
		return "DropTable"
	case opListTables:
		return "ListTables"
	case opMatchTables:
		return "MatchTables"
	case opDeleteWhere:
		return "DeleteWhere"
	case opQueryRaw:
		return "QueryRaw"
	case opCommitIdem:
		return "CommitIdempotent"
	case opArchiveAggregate:
		return "ArchiveAggregate"
	case opQueryKeys:
		return "QueryKeys"
	case opTxnQuery:
		return "TxnQuery"
	case opTxnQueryKeys:
		return "TxnQueryKeys"
	case opQueryRawProjRefs:
		return "QueryRawProjectRefs"
	case opQueryRawWire:
		return "QueryRawWire"
	case opQueryRawWireOpts:
		return "QueryRawWireOpts"
	case opQueryValues:
		return "QueryValues"
	case opJoin:
		return "Join"
	case opJoinWire:
		return "JoinWire"
	case opJoinChain:
		return "JoinChain"
	case opJoinChainWire:
		return "JoinChainWire"
	case opAggregateNamed:
		return "AggregateNamed"
	case opArchiveAggregateNamed:
		return "ArchiveAggregateNamed"
	case opAggregateTyped:
		return "AggregateTyped"
	case opArchiveAggregateTyped:
		return "ArchiveAggregateTyped"
	case opAggregateGroupExpr:
		return "AggregateGroupExpr"
	case opArchiveAggregateGroupExpr:
		return "ArchiveAggregateGroupExpr"
	case opAggregateExpr:
		return "AggregateExpr"
	case opArchiveAggregateExpr:
		return "ArchiveAggregateExpr"
	case opInsertSelectExpr:
		return "InsertSelectExpr"
	case opJoinAgg:
		return "JoinAggregate"
	case opAggregateFiltered:
		return "AggregateFiltered"
	case opArchiveAggregateFiltered:
		return "ArchiveAggregateFiltered"
	case opArchiveAggregateStats:
		return "ArchiveAggregateStats"
	case opArchiveAppend:
		return "ArchiveAppend"
	case opArchiveAppendWire:
		return "ArchiveAppendWire"
	case opNewAdWire:
		return "NewClassAdWire"
	case opNewAdBatchWire:
		return "NewClassAdBatchWire"
	case opSetRole:
		return "SetRole"
	case opAs:
		return "As"
	case opArchiveCreate:
		return "ArchiveCreate"
	case opArchiveList:
		return "ArchiveList"
	case opArchiveQuery:
		return "ArchiveQuery"
	case opArchiveRotate:
		return "ArchiveRotate"
	case opAttrTypes:
		return "AttrTypes"
	case opJoinBand:
		return "JoinBand"
	case opJoinBandExplain:
		return "JoinBandExplain"
	case opJoinBandWire:
		return "JoinBandWire"
	case opQueryRawProj:
		return "QueryRawProj"
	case opQueryRawProjRefsStats:
		return "QueryRawProjRefsStats"
	case opQueryRawProjSeq:
		return "QueryRawProjSeq"
	case opRestore:
		return "Restore"
	case opRestoreChunk:
		return "RestoreChunk"
	case opRestoreEnd:
		return "RestoreEnd"
	case opSnapshot:
		return "Snapshot"
	case opTopK:
		return "TopK"
	case opTopKRows:
		return "TopKRows"
	case opTopKStats:
		return "TopKStats"
	case opCancel:
		return "Cancel"
	}
	return "op(unknown)"
}

// status codes returned in a response frame.
const (
	stOK           int32 = 0
	stErr          int32 = -1 // generic error; payload is a UTF-8 message
	stMissing      int32 = -2 // key/attribute absent
	stConflict     int32 = -3 // commit had write-write conflicts; payload = conflicted keys
	stBadReq       int32 = -4 // malformed request
	stStream       int32 = 1  // one streamed result frame; more may follow
	stStreamEnd    int32 = 2  // end of a stream (no payload)
	stStreamStats  int32 = 3  // a scan-stats trailer (ScanStats), sent just before stStreamEnd by a *Stats op
	stStreamCursor int32 = 4  // a resume cursor, sent just before stStreamEnd by a paginated op
	// stStreamJoinStats is a join's execution statistics (db.JoinStats as JSON), sent by a
	// join opcode that was asked for them, after the last row and before whatever ends the
	// stream -- the terminator, or the error a limit met part way through produces.
	//
	// Its own status rather than stStreamStats, which carries a differently shaped payload.
	// The two could not collide, since a client knows which op it issued, but a status whose
	// payload depends on the request is the kind of thing that is read with the wrong decoder
	// exactly once.
	stStreamJoinStats int32 = 5
)

// frameStatus reads the status field of a response frame (bytes 8..12).
func frameStatus(frame []byte) int32 {
	if len(frame) < 12 {
		return stErr
	}
	return int32(binary.LittleEndian.Uint32(frame[8:]))
}

// A request frame is [reqID u64][op u8][fields...]; a response frame is
// [reqID u64][status i32][payload...]. Every field written by putBytes is a u32
// length prefix followed by the bytes, so frames parse without a schema.

var errShort = errors.New("dbrpc: short frame")

// --- frame builders (raw bytes; no ClassAd framing, minimal allocation) ---

func putU64(b []byte, v uint64) []byte { return binary.LittleEndian.AppendUint64(b, v) }
func putI32(b []byte, v int32) []byte  { return binary.LittleEndian.AppendUint32(b, uint32(v)) }
func putU8(b []byte, v byte) []byte    { return append(b, v) }

// req starts a request frame: [reqID u64][op u8].
func req(reqID uint64, o op) []byte {
	return putU8(putU64(make([]byte, 0, 32), reqID), byte(o))
}

// frameReqID reads just the leading request/response id (for demux routing).
func frameReqID(frame []byte) (uint64, bool) {
	if len(frame) < 8 {
		return 0, false
	}
	return binary.LittleEndian.Uint64(frame), true
}

// frameOp reads the op byte of a request frame ([reqID u64][op u8]) without allocating a
// reader -- cheap enough for the per-call timing seam. Returns false if the frame is short.
func frameOp(frame []byte) (op, bool) {
	if len(frame) < 9 {
		return 0, false
	}
	return op(frame[8] &^ opExtFlag), true
}

func putBytes(b, v []byte) []byte {
	b = binary.LittleEndian.AppendUint32(b, uint32(len(v)))
	return append(b, v...)
}
func putStr(b []byte, s string) []byte {
	b = binary.LittleEndian.AppendUint32(b, uint32(len(s)))
	return append(b, s...)
}

// reader consumes a frame body left to right.
type reader struct {
	b   []byte
	err error
}

func (r *reader) u64() uint64 {
	if r.err != nil || len(r.b) < 8 {
		r.fail()
		return 0
	}
	v := binary.LittleEndian.Uint64(r.b)
	r.b = r.b[8:]
	return v
}
func (r *reader) i32() int32 {
	if r.err != nil || len(r.b) < 4 {
		r.fail()
		return 0
	}
	v := int32(binary.LittleEndian.Uint32(r.b))
	r.b = r.b[4:]
	return v
}

// optI32 reads a trailing i32 that a request MAY carry, reporting whether it was there. It
// exists for a field appended to an opcode that shipped without one: an older client simply
// sends a shorter frame, and reading its absence as a malformed request would refuse a request
// that is entirely well formed. It never sets err, so a short frame stays readable.
func (r *reader) optI32() (int32, bool) {
	if r.err != nil || len(r.b) < 4 {
		return 0, false
	}
	return r.i32(), true
}

// optU8 reads a trailing byte that a request MAY carry, reporting whether it was there. It is
// optI32 for a flag: an opcode that shipped without the byte is still sent by older clients,
// and refusing their shorter frame as malformed would refuse a request that is well formed.
// It never sets err, so a short frame stays readable.
func (r *reader) optU8() (uint8, bool) {
	if r.err != nil || len(r.b) < 1 {
		return 0, false
	}
	return r.u8(), true
}

func (r *reader) u8() uint8 {
	if r.err != nil || len(r.b) < 1 {
		r.fail()
		return 0
	}
	v := r.b[0]
	r.b = r.b[1:]
	return v
}

// bytesRef returns the next length-prefixed field as a sub-slice of the frame (no
// copy); callers that retain it past the frame's lifetime must copy.
func (r *reader) bytesRef() []byte {
	if r.err != nil || len(r.b) < 4 {
		r.fail()
		return nil
	}
	n := int(binary.LittleEndian.Uint32(r.b))
	r.b = r.b[4:]
	if n < 0 || len(r.b) < n {
		r.fail()
		return nil
	}
	v := r.b[:n]
	r.b = r.b[n:]
	return v
}

// uvarint reads one unsigned varint, failing the reader rather than returning a plausible zero
// on a truncated or malformed one -- a code read as 0 would be a real dictionary entry.
func (r *reader) uvarint() uint64 {
	if r.err != nil {
		return 0
	}
	v, n := binary.Uvarint(r.b)
	if n <= 0 {
		r.fail()
		return 0
	}
	r.b = r.b[n:]
	return v
}

func (r *reader) str() string { return string(r.bytesRef()) }
func (r *reader) fail()       { r.err = errShort }

// reqHeader / respHeader parse the fixed prefixes. reqHeader also removes a request's
// extension block, so body is the same whether or not the request carried one.
func reqHeader(frame []byte) (reqID uint64, o op, body *reader, ok bool) {
	reqID, o, body, _, ok = reqHeaderExt(frame)
	return reqID, o, body, ok
}

// reqHeaderExt is reqHeader returning the extension block too. ok is false only when the
// frame is too short to name a request; a malformed extension block leaves ok true, with
// ext.malformed set and an empty body, because the request can still be answered.
func reqHeaderExt(frame []byte) (reqID uint64, o op, body *reader, ext frameExt, ok bool) {
	r := &reader{b: frame}
	reqID = r.u64()
	raw := r.u8()
	if r.err != nil {
		return 0, 0, nil, frameExt{}, false
	}
	o = op(raw &^ opExtFlag)
	if raw&opExtFlag != 0 {
		b, e, eok := splitExt(r.b)
		if !eok {
			r.b = nil
			return reqID, o, r, frameExt{malformed: true}, true
		}
		r.b = b
		ext = e
	}
	return reqID, o, r, ext, true
}

// respHeader parses a response frame header. reqID is returned for symmetry with reqHeader
// and because the frame carries it either way; no caller needs it today.
func respHeader(frame []byte) (reqID uint64, status int32, body *reader, ok bool) { //nolint:unparam // see above
	r := &reader{b: frame}
	reqID = r.u64()
	status = r.i32()
	if r.err != nil {
		return 0, 0, nil, false
	}
	return reqID, status, r, true
}

// Wire-row request flags, carried by opQueryRawWireOpts.
const (
	// wireFlagRefs closes the projection under the projected expressions' own attribute
	// references, per record, so each row evaluates self-contained at the consumer.
	wireFlagRefs uint32 = 1 << 0

	// wireFlagsKnown is every bit this server implements. A request carrying anything else
	// is refused with stBadReq before a single row, which is what makes a flag as safe to
	// add as an opcode: a newer client asking for something this server cannot do finds out
	// immediately instead of receiving rows that silently lack it.
	wireFlagsKnown = wireFlagRefs | wireFlagNames
)

// The item kinds of an opTopKRows reply stream. See that opcode for the framing.
const (
	topKItemGroup uint8 = 0
	topKItemRow   uint8 = 1
)
