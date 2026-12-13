package dbrpc

import (
	"sort"
	"strconv"
	"strings"
)

// Protocol versioning: how a client learns what a server can do without asking
// it to fail first.
//
// Every capability added to dbrpc before this was discovered by probing. The
// client issued the new request; a server too old answered stBadReq; the client
// mapped that to an Err*Unsupported sentinel and reissued the old request. It
// works, and it has three costs that got worse with each addition.
//
// It puts a fallback path behind every feature -- eleven of them by now -- and
// each is reachable only against a server old enough to refuse. A deployment
// running one version exercises none of them, so the code that exists purely
// for mixed-version sites is the code no test touches.
//
// It conflates failures. stBadReq means "malformed request", and a server that
// does not implement an opcode answers the same way, so four of the sentinels
// cannot tell "too old" from "you sent nonsense". A genuinely bad constraint
// comes back as ErrProjectRefsUnsupported and silently drops the caller onto a
// slower path that then fails for the real reason.
//
// And it costs a wasted round trip per connection per feature, on exactly the
// link where that hurts most: a mixed-version site.
//
// A server now states its protocol version and feature list once, in the CEDAR
// post-authentication ad, which both ends keep with the cached session. The
// client reads them before issuing anything. See the Supports contract below
// for what absence means -- it is the part that is easy to get wrong.

// ProtocolVersion is the dbrpc protocol this build speaks.
//
// It is advertised for coarse checks and for operators reading a log; what a
// caller should branch on is a Feature, because a server may be built without
// one. Bump it when an opcode is added or an existing opcode's reply changes
// shape, and add a Feature for anything a client would otherwise probe for.
const ProtocolVersion = 18

// Session attribute names carried in the CEDAR post-authentication ad. The
// application wires these through: a server publishes ServerSessionAttrs() as
// its cedar SecurityConfig.SessionAttrs, and a client asks for
// ClientSessionAttrNames() in WantSessionAttrs, then hands what it captured to
// NewClient via WithPeerSessionAttrs.
//
// They are strings rather than integers because the handshake ad is read by
// peers of several vintages, and a string reads back identically everywhere.
const (
	SessionAttrProtocol = "DBProtocolVersion"
	SessionAttrFeatures = "DBProtocolFeatures"
)

// A Feature is one capability a client would otherwise have to probe for. The
// string values are protocol, not display: they go on the wire and a released
// name must never change meaning.
type Feature string

const (
	// FeatProjectRefs is the reference-chasing projection (opQueryRawProjRefs).
	FeatProjectRefs Feature = "projrefs"
	// FeatRawWire is the wire-form row stream (opQueryRawWire).
	FeatRawWire Feature = "rawwire"
	// FeatRawWireRefs is the reference-chasing wire-form row stream.
	FeatRawWireRefs Feature = "rawwirerefs"
	// FeatPagination is cursor-resumed projected reads (opQueryRawProjSeq).
	FeatPagination Feature = "pagination"
	// FeatTopK is the server-side ordered top-K read (opTopK).
	FeatTopK Feature = "topk"
	// FeatArchiveAggregate is GROUP BY over an archive table.
	FeatArchiveAggregate Feature = "archiveagg"
	// FeatBucketedAggregate is GROUP BY with server-side bucketing.
	FeatBucketedAggregate Feature = "bucketagg"
	// FeatExtendedAggregate is the extended aggregate frame (bucket widths,
	// filtered aggregates).
	FeatExtendedAggregate Feature = "extagg"
	// FeatWatchWire is the wire-form change feed.
	FeatWatchWire Feature = "watchwire"
	// FeatTxnRead is a transaction-scoped read.
	FeatTxnRead Feature = "txnread"
	// FeatJoin is the server-side two-table join (opJoin).
	//
	// The FIRST feature added after advertisement existed, which changes what silence
	// means for it. Every feature above predates advertisement, so a peer that says
	// nothing may still implement it and SupportUnknown is not a no. Nothing that
	// advertises nothing can implement this one, because advertisement shipped first --
	// so for this feature, and every one added from here, unknown IS no. See
	// SupportsNewer.
	FeatJoin Feature = "join"

	// FeatQueryValues is the typed, evaluated value-batch stream (opQueryValues). Like
	// FeatJoin it postdates advertisement, so a peer that says nothing does not have it.
	FeatQueryValues Feature = "queryvalues"

	// FeatJoinWire is the wire-form, batched join row stream (opJoinWire). Postdates
	// advertisement, so silence is a no -- and a peer that advertises FeatJoin but not this
	// one is a server that can join and cannot batch, which is exactly the fallback the
	// client takes.
	FeatJoinWire Feature = "joinwire"

	// FeatValueDict is the DICTIONARY form of a string column in the value stream
	// (KindStringDict, requested with valueFlagDict). Postdates advertisement, so silence is
	// a no -- and it must be, because an older server REFUSES a request flag it does not
	// know rather than ignoring it, so asking a silent peer would turn an optimization into
	// an error.
	FeatValueDict Feature = "valuedict"

	// FeatJoinChain is the join over a CHAIN of tables (opJoinChain), and FeatJoinChainWire
	// is its wire-form reply (opJoinChainWire). Both postdate advertisement, so a peer that
	// says nothing does not have them -- and a peer advertising FeatJoin says nothing about
	// either, because a two-table join is what a build without chains has.
	FeatJoinChain     Feature = "joinchain"
	FeatJoinChainWire Feature = "joinchainwire"

	// FeatJoinExplain is the join access-path report (opJoinExplain, opJoinChainExplain).
	// Postdates advertisement, so silence is a no.
	//
	// One feature for both opcodes, unlike the join itself. A server gains the two
	// together -- they are one handler over the two body layouts -- and the thing that
	// made FeatJoinChain separate does not apply: a build without chains cannot answer
	// either, because it has no chain planner to report on.
	FeatJoinExplain Feature = "joinexplain"

	// FeatEvalTypes is the EVALUATED half of the attribute type report (opAttrTypes with
	// attrFlagEvaluate). Postdates advertisement, so silence is a no.
	//
	// It is a feature rather than a probe precisely because the old reply is a valid one:
	// a server without it answers the request, successfully, with stored classes only. A
	// client that inferred support from a non-error would conclude that every
	// expression-valued attribute is untypeable, which is the wrong answer rather than a
	// missing one.
	FeatEvalTypes Feature = "evaltypes"

	// FeatNamedAggregate is the aggregate frame carrying an aggregate's NAME
	// (opAggregateNamed, opArchiveAggregateNamed), which is what lets a request reach a
	// user-defined aggregate the server has registered. Postdates advertisement, so silence
	// is a no -- but silence is still probed rather than refused outright, because the
	// probe's answer is a clean stBadReq before any row.
	//
	// What the server registered is a separate question this cannot answer: the feature
	// says the NAME crosses, not that any particular name resolves. A name the server does
	// not know fails the query with db.ErrNoSuchAggregate, which is a different error for a
	// different cause, and deliberately not an "undefined" column.
	FeatNamedAggregate Feature = "namedagg"

	// FeatTypedGroups is the aggregate reply whose GROUP cells are tagged VALUES rather
	// than the group's rendered text (opAggregateTyped, opArchiveAggregateTyped).
	// Postdates advertisement, so silence is a no.
	//
	// A client that does not get it is not stuck: db.ParseGroupValue reads the rendered
	// text back, and the client fills AggRow.GroupValues with it, so a caller sees values
	// from every server. The feature is what saves the round trip through text, not what
	// makes the values available -- which is why its absence costs accuracy nowhere and
	// needs no fallback path in the caller.
	FeatTypedGroups Feature = "typedgroups"

	// FeatGroupExpr is the aggregate whose group columns may be EXPRESSIONS (db.GroupCol.Expr;
	// opAggregateGroupExpr, opArchiveAggregateGroupExpr). Postdates advertisement, so silence is
	// a no; a silent peer is still probed, and refuses with ErrGroupExprUnsupported.
	FeatGroupExpr Feature = "groupexpr"

	// FeatAggExpr is the aggregate whose arguments may be EXPRESSIONS (db.AggSpec.Expr;
	// opAggregateExpr, opArchiveAggregateExpr, opInsertSelectExpr), with group expressions on the
	// same frames. Postdates advertisement, so silence is a no; a silent peer is still probed, and
	// refuses with ErrAggExprUnsupported.
	FeatAggExpr Feature = "aggexpr"

	// FeatQuantiles is the distribution aggregates: exact MEDIAN and PERCENTILE, APPROX_MEDIAN,
	// APPROX_PERCENTILE and STDDEV (db.AggMedian ... db.AggStddev), on the expression opcodes.
	// Postdates advertisement, so silence is a no; a silent peer is probed, and refuses.
	FeatQuantiles Feature = "quantiles"

	// FeatJoinAgg is the GROUP BY over a join's rows, reduced in the store (opJoinAgg).
	// Postdates advertisement, so silence is a no.
	//
	// One feature for the two body layouts the opcode carries, unlike the row-streaming
	// join, where FeatJoinChain is separate. Nothing is lost by that: a server advertising
	// this has the handler, and whether it can also fold in a THIRD table is a property of
	// its catalog that FeatJoinChain already states. A client sending a chain asks for both.
	//
	// A peer advertising FeatJoin says nothing about this one. The two share a planner and
	// nothing else -- a server can stream joined rows perfectly well and have no reduce
	// engine wired to them -- so inferring one from the other would be the definite yes
	// that turns out wrong.
	FeatJoinAgg Feature = "joinagg"

	// FeatJoinBand is the join carrying ordered WINDOWS over a folded side (db.JoinBand):
	// the band opcodes, and the two layout values that reach the reduce opcode. Postdates
	// advertisement, so silence is a no.
	//
	// One feature for all four funnels, unlike the chain, which has one per funnel. The
	// thing that made those separate does not apply: a band is a property of the CATALOG's
	// join -- it either honours a window or it does not -- and no funnel can have it while
	// another lacks it. What a funnel can lack is the funnel, so a banded request asks for
	// this AND for the feature its unbanded form would have needed.
	//
	// It is the feature whose absence matters most to get right. Every other one here
	// degrades to a slower path or a less precise answer; a band that went missing would
	// pair the rows its window excludes, and a superset of the right rows is not a
	// recognisable failure.
	FeatJoinBand Feature = "joinband"

	// FeatTopKRows is the server-side "K best rows per group" read (opTopKRows), the
	// pushdown for a ranking window. It postdates advertisement, so a peer that says
	// nothing does not have it.
	FeatTopKRows Feature = "topkrows"

	// FeatJoinStats is the join's EXECUTION statistics, returned as a trailer on the join
	// opcodes when the request asks for them (db.JoinStats: which access path each step
	// took and why, what the planner priced the orientations at, and how much work it did).
	// Postdates advertisement, so silence is a no.
	//
	// It must be a feature rather than a probe, and that is the whole point of it. The
	// request byte is trailing and optional, so a server that does not know it answers the
	// query perfectly well and simply sends no trailer -- which is indistinguishable, at the
	// client, from a server that ran the join and used no index. Those are different facts:
	// one is "nobody told me", the other is "it scanned". A client that could not tell them
	// apart would reintroduce, across the wire, exactly the ambiguity db.JoinStats.ProbeWhy
	// exists to remove inside the store.
	//
	// Distinct from FeatJoinExplain, which answers how a join WOULD run without running it.
	// A plan and the run that followed it are different questions, and a store that can
	// state the first need not have been taught to report the second.
	FeatJoinStats Feature = "joinstats"

	// FeatPrimaryKey is a table's declared PRIMARY KEY: reading it, and setting it.
	// Postdates advertisement, so silence is a no.
	FeatPrimaryKey Feature = "primarykey"

	// FeatInsertSelect is the server-side roll-up: reduce one table, write the rows into
	// another, reply with a count. Postdates advertisement, so silence is a no.
	//
	// Separate from FeatPrimaryKey although the roll-up is useless without one, because the
	// declaration is useful on its own -- it is what makes a table's row identity explicit
	// for anything that writes to it -- and a build could carry it without the roll-up.
	FeatInsertSelect Feature = "insertselect"

	// FeatInsertRows is the server-side row copy: INSERT ... SELECT with no GROUP BY, which
	// moves rows rather than summarising them. Postdates advertisement, so silence is a no.
	//
	// Separate from FeatInsertSelect because they are separate opcodes bounding separate
	// risks, and a client has to know which one it may send: a server carrying the roll-up
	// need not carry the copy, and a client that assumed otherwise would have its statement
	// refused as malformed rather than as unimplemented.
	FeatInsertRows Feature = "insertrows"

	// FeatFrameExt is the request extension block: a server with it reads the op byte's
	// extension bit and strips the trailer it marks (see frameext.go). Postdates
	// advertisement, so silence is a no -- and it must be, because an older server reads
	// a flagged op byte as an opcode it does not know and refuses the request.
	//
	// Unlike every other feature here it names no operation. It is what lets a client
	// attach per-request metadata, such as a trace context, to any of them.
	FeatFrameExt Feature = "frameext"

	// FeatStreamCancel is opCancel: a client that stops reading a stream early tells the
	// server, which stops the request's work and ends the stream at once. Postdates
	// advertisement, so silence is a no.
	//
	// It must be a feature, not a probe. A server without it answers the cancel frame with
	// stBadReq, under the cancel's own request id, which reaches no caller; so a client that
	// sent one regardless would see nothing wrong while the server ran the stream to its end,
	// which is exactly what the feature exists to stop.
	FeatStreamCancel Feature = "streamcancel"

	// FeatWireNames is the name-table form of a wire-row stream (wireFlagNames): rows with
	// interned keys, against the request's projection plus names the stream sends once each.
	// See wirenames.go. Postdates advertisement, so silence is a no -- and it must be, because
	// an older server refuses the flag on opQueryRawWireOpts and IGNORES the trailing byte the
	// other wire-row ops carry it in, answering inline rows the client would misread.
	FeatWireNames Feature = "wirenames"

	// FeatArchiveAppendWire is opArchiveAppendWire: an archive append carrying the ad as a
	// self-contained wire record rather than old-ClassAd text, so a value that text cannot hold --
	// a string holding a newline -- is appended as it is. Postdates advertisement, so silence is a
	// no.
	FeatArchiveAppendWire Feature = "archiveappendwire"

	// FeatWireWrites is opNewAdWire and opNewAdBatchWire, the transaction's NewClassAd writes in
	// the same form. Not advertised by a server whose propose hook can replicate only old-ClassAd
	// text (SetProposeHook rather than SetProposeHookWire). Postdates advertisement, so silence is
	// a no.
	FeatWireWrites Feature = "wirewrites"
)

// featuresPredatingAdvertisement are the features that existed before a server advertised
// anything, and so may be present in a peer that advertises nothing. A feature NOT in this
// set cannot be in such a peer: advertisement shipped before it did.
//
// This is the fact that makes SupportUnknown mean two different things, and it is recorded
// as data rather than left to each caller to remember.
var featuresPredatingAdvertisement = map[Feature]bool{
	FeatProjectRefs: true, FeatRawWire: true, FeatRawWireRefs: true, FeatPagination: true,
	FeatTopK: true, FeatArchiveAggregate: true, FeatBucketedAggregate: true,
	FeatExtendedAggregate: true, FeatWatchWire: true, FeatTxnRead: true,
}

// serverFeatures is what this build implements. Adding an opcode means adding
// its Feature here, or clients keep probing for it.
var serverFeatures = []Feature{
	FeatProjectRefs,
	FeatRawWire,
	FeatRawWireRefs,
	FeatPagination,
	FeatTopK,
	FeatArchiveAggregate,
	FeatBucketedAggregate,
	FeatExtendedAggregate,
	FeatWatchWire,
	FeatTxnRead,
	FeatJoin,
	FeatJoinWire,
	FeatJoinChain,
	FeatJoinChainWire,
	FeatQueryValues,
	FeatValueDict,
	FeatEvalTypes,
	FeatNamedAggregate,
	FeatJoinExplain,
	FeatTypedGroups,
	FeatJoinAgg,
	FeatJoinStats,
	FeatPrimaryKey,
	FeatInsertSelect,
	FeatInsertRows,
	FeatJoinBand,
	FeatTopKRows,
	FeatFrameExt,
	FeatStreamCancel,
	FeatWireNames,
	FeatGroupExpr,
	FeatAggExpr,
	FeatQuantiles,
	FeatArchiveAppendWire,
	FeatWireWrites,
	FeatActingUser,
}

// ServerSessionAttrs is what a dbrpc BUILD implements. Pass it as the cedar
// SecurityConfig.SessionAttrs of the listener serving dbrpc.
//
// Prefer (*Server).SessionAttrs when a Server exists: some features depend on what the
// server was given rather than on how it was built, and advertising one this server cannot
// serve is worse than advertising nothing -- a definite yes sends the client down a path
// that then fails, which is the situation advertisement exists to prevent.
func ServerSessionAttrs() map[string]string {
	return sessionAttrsFor(serverFeatures)
}

// SessionAttrs is what THIS server can serve: the build's features, minus any this
// particular server cannot honour.
//
// A join is the case that forces the distinction. It reads two tables, so it needs a
// catalog; a server made with NewServer holds a single database and has no second table to
// join against. Advertising FeatJoin from it would be a definite yes that is wrong.
func (s *Server) SessionAttrs() map[string]string {
	feats := make([]Feature, 0, len(serverFeatures))
	for _, f := range serverFeatures {
		if f == FeatJoin {
			if _, ok := s.cat.(joinCatalog); !ok {
				continue
			}
		}
		// The wire-form join needs the same catalog AND the capability to produce wire
		// rows from it. They are separate interfaces, so a catalog could have one and not
		// the other, and advertising on the strength of the other one would be the wrong
		// kind of yes.
		if f == FeatJoinWire {
			if _, ok := s.cat.(joinWireCatalog); !ok {
				continue
			}
		}
		// A wire-form NewClassAd through a propose hook that replicates only text would be
		// acknowledged and then replicated as a different value.
		if f == FeatWireWrites && !s.acceptsWireNewAds() {
			continue
		}
		// A chain needs the same catalog AND a join that accepts more than two tables.
		// The second is not implied by the first: a catalog from an older build has the
		// same Join method and would answer a chain request with a different query.
		if f == FeatJoinChain {
			if _, ok := s.cat.(joinCatalog); !ok || !catalogJoinsChains(s.cat) {
				continue
			}
		}
		if f == FeatJoinChainWire {
			if _, ok := s.cat.(joinWireCatalog); !ok || !catalogJoinsChains(s.cat) {
				continue
			}
		}
		// Explaining a join is its own capability, not one implied by running one: the
		// report describes decisions a catalog from an older build makes without being
		// able to name them.
		if f == FeatJoinExplain {
			if _, ok := s.cat.(joinExplainCatalog); !ok {
				continue
			}
		}
		// Reducing a join is its own capability for the same reason explaining one is: a
		// catalog that streams joined rows need not have a reduce engine reading them,
		// and advertising on the strength of joinCatalog would send a client down a path
		// that then fails.
		if f == FeatJoinAgg {
			if _, ok := s.cat.(joinAggCatalog); !ok {
				continue
			}
		}
		// A band needs a catalog that HONOURS one, which having a Join method does not
		// say: a catalog from a build that predates bands has the same method and would
		// run the join with the window dropped. Of all the yes-that-is-wrong cases here
		// this is the one that does not announce itself, because the answer it produces
		// is a superset rather than an error.
		if f == FeatJoinBand {
			if _, ok := s.cat.(joinCatalog); !ok || !catalogJoinsBands(s.cat) {
				continue
			}
		}
		// The statistics ride the join opcodes, so a server with no catalog to join
		// against has no join to report on. Gated on the same capability FeatJoin is, and
		// on nothing more: filling the statistics is not a separate ability the catalog
		// may lack -- the join fills them to decide what it is doing, and these handlers
		// write what it filled whenever a request asks.
		if f == FeatJoinStats {
			if _, ok := s.cat.(joinCatalog); !ok {
				continue
			}
		}
		feats = append(feats, f)
	}
	return sessionAttrsFor(feats)
}

func sessionAttrsFor(feats []Feature) map[string]string {
	names := make([]string, len(feats))
	for i, f := range feats {
		names[i] = string(f)
	}
	sort.Strings(names)
	return map[string]string{
		SessionAttrProtocol: strconv.Itoa(ProtocolVersion),
		SessionAttrFeatures: strings.Join(names, ","),
	}
}

// ClientSessionAttrNames is what a dbrpc client should capture from the peer.
// Pass it as the cedar SecurityConfig.WantSessionAttrs of the dialer.
func ClientSessionAttrNames() []string {
	return []string{SessionAttrProtocol, SessionAttrFeatures}
}

// Support is a peer's answer about one feature. It has three values, not two,
// because "the peer did not say" is a real and common answer that must not be
// collapsed into either of the others.
type Support int

const (
	// SupportUnknown means the peer advertised nothing: it predates
	// advertisement, or it is reached over a transport that carries none. It
	// says nothing about whether the feature works -- every feature named here
	// existed before advertisement did, so a silent peer may well implement it.
	// Probe, or emulate, or refuse with a message that says which.
	SupportUnknown Support = iota
	// SupportNo means the peer advertised its features and this was not among
	// them. This is a definite no, so a caller must not issue the request to
	// find out.
	SupportNo
	// SupportYes means the peer named the feature. Issue the request directly;
	// a fallback here is unreachable code.
	SupportYes
)

func (s Support) String() string {
	switch s {
	case SupportYes:
		return "yes"
	case SupportNo:
		return "no"
	default:
		return "unknown"
	}
}

// A ClientOption configures a Client at construction.
type ClientOption func(*Client)

// WithPeerSessionAttrs gives the client what the peer advertised, as captured
// from the CEDAR handshake under ClientSessionAttrNames. Attributes that are
// absent or unparseable leave the peer unknown, which is the safe reading.
func WithPeerSessionAttrs(attrs map[string]string) ClientOption {
	return func(c *Client) {
		if len(attrs) == 0 {
			return
		}
		// Whatever the attrs turn out to say, this client has now been told what the
		// peer advertised, so a feature missing from them is the PEER's silence.
		c.peerAttrsGiven = true
		raw, ok := attrs[SessionAttrFeatures]
		if !ok {
			// A version without a feature list tells us the peer advertises,
			// but not what it has. Record the version; leave features unknown.
			c.peerProtocol = parseProtocol(attrs[SessionAttrProtocol])
			return
		}
		c.peerProtocol = parseProtocol(attrs[SessionAttrProtocol])
		c.peerFeatures = make(map[Feature]bool)
		for _, name := range strings.Split(raw, ",") {
			if name = strings.TrimSpace(name); name != "" {
				c.peerFeatures[Feature(name)] = true
			}
		}
	}
}

// parseProtocol reads an advertised version, returning 0 for anything that is
// not a positive integer -- an unreadable claim is no claim.
func parseProtocol(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// PeerProtocol is the protocol version the server advertised, or 0 if it
// advertised none. Prefer Supports for deciding what to send.
func (c *Client) PeerProtocol() int { return c.peerProtocol }

// Supports reports whether the server can serve f.
//
// The three-valued answer is the point: SupportUnknown is not a no. Treating it
// as one would refuse work that an un-advertising server does perfectly well,
// which is every server built before this existed.
//
// For a feature added AFTER advertisement, that reasoning inverts and SupportsNewer says so.
func (c *Client) Supports(f Feature) Support {
	if c.peerFeatures == nil {
		return SupportUnknown
	}
	if c.peerFeatures[f] {
		return SupportYes
	}
	return SupportNo
}

// SupportsNewer reports whether to USE f, resolving the unknown case by when f was
// introduced.
//
// Supports answers what the peer said. This answers what to do about it, which differs for
// the two kinds of feature. For one that predates advertisement, silence is uninformative
// and the caller should still try -- so this reports true, preserving the existing
// probe-and-fall-back behaviour. For one introduced after advertisement, silence is
// conclusive: a peer that advertises nothing was built before advertisement, which was built
// before the feature, so it cannot have it. Issuing the request would buy a guaranteed
// round-trip rejection.
//
// Having this as its own call rather than folding the rule into Supports keeps the
// distinction visible at the call site, where the question is "should I send this" and the
// answer depends on something the feature name alone does not carry.
func (c *Client) SupportsNewer(f Feature) bool {
	switch c.Supports(f) {
	case SupportYes:
		return true
	case SupportNo:
		return false
	default:
		return featuresPredatingAdvertisement[f]
	}
}
