package collections

import "sync/atomic"

// chainLinkKind names what was wrong with a bucket-chain link that could not be followed.
type chainLinkKind uint8

const (
	linkSegOutOfRange chainLinkKind = iota // the link names a segment index past the end of the shard's segments
	linkSegReaped                          // the link names a segment slot that has been reaped
	linkOffsetOutside                      // the segment exists, but the offset does not hold a whole record inside it
	linkKindMax                            // not a kind; bounds the counter array
)

func (k chainLinkKind) String() string {
	switch k {
	case linkSegOutOfRange:
		return "segment-out-of-range"
	case linkSegReaped:
		return "segment-reaped"
	case linkOffsetOutside:
		return "offset-outside-segment"
	}
	return "unknown"
}

// chainSite names the walk that found an unusable link. Each segForLoc caller passes its own, so
// the per-site counts sum to CorruptChainLinks.
type chainSite uint8

const (
	siteFindCurrent   chainSite = iota // current-record lookup (Get, keyExists, endsInDelta)
	siteFindVisible                    // snapshot lookup (Txn reads)
	siteConflict                       // a commit's write-write conflict check
	siteChainVersions                  // a delta chain's version walk (reads of a delta, collapse)
	siteResolve                        // a location already found by a lookup or by the sealed key index
	siteNewestWhole                    // compaction's search for a key's newest whole record
	siteDirRebuild                     // the splice of reclaimed segments out of a bucket chain
	siteOther                          // anything else
	siteMax                            // not a site; bounds the counter array
)

func (s chainSite) String() string {
	switch s {
	case siteFindCurrent:
		return "find-current"
	case siteFindVisible:
		return "find-visible"
	case siteConflict:
		return "conflict-check"
	case siteChainVersions:
		return "chain-versions"
	case siteResolve:
		return "resolve"
	case siteNewestWhole:
		return "newest-whole"
	case siteDirRebuild:
		return "dir-rebuild"
	case siteOther:
		return "other"
	}
	return "unknown"
}

// corruptChainLinksBy splits corruptChainLinks by what was wrong with the link and which walk
// found it. The cells always sum to corruptChainLinks.
var corruptChainLinksBy [linkKindMax][siteMax]atomic.Int64

// noteCorruptLink counts one link that could not be followed. Called only on the failure path.
func noteCorruptLink(kind chainLinkKind, site chainSite) {
	corruptChainLinks.Add(1)
	corruptChainLinksBy[kind][site].Add(1)
}

// CorruptChainLinkCount is one cell of CorruptChainLinkCounts.
type CorruptChainLinkCount struct {
	// Kind is what was wrong with the link: "segment-out-of-range", "segment-reaped" or
	// "offset-outside-segment".
	Kind string
	// Site is the walk that found it: "find-current", "find-visible", "conflict-check",
	// "chain-versions", "resolve", "newest-whole", "dir-rebuild" or "other".
	Site  string
	Count int64
}

// CorruptChainLinkKindNames lists every Kind CorruptChainLinkCounts can report.
func CorruptChainLinkKindNames() []string {
	out := make([]string, 0, linkKindMax)
	for k := chainLinkKind(0); k < linkKindMax; k++ {
		out = append(out, k.String())
	}
	return out
}

// CorruptChainLinkSiteNames lists every Site CorruptChainLinkCounts can report.
func CorruptChainLinkSiteNames() []string {
	out := make([]string, 0, siteMax)
	for s := chainSite(0); s < siteMax; s++ {
		out = append(out, s.String())
	}
	return out
}

// CorruptChainLinkCounts reports CorruptChainLinks split by kind and by the walk that found the
// link, across every collection in this process. Every (kind, site) pair is present, including
// those at zero, and the counts sum to CorruptChainLinks.
func CorruptChainLinkCounts() []CorruptChainLinkCount {
	out := make([]CorruptChainLinkCount, 0, int(linkKindMax)*int(siteMax))
	for k := chainLinkKind(0); k < linkKindMax; k++ {
		for s := chainSite(0); s < siteMax; s++ {
			out = append(out, CorruptChainLinkCount{Kind: k.String(), Site: s.String(), Count: corruptChainLinksBy[k][s].Load()})
		}
	}
	return out
}
