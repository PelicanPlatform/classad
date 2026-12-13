package dbrpc

import "fmt"

// Authorization beyond reading and writing ads.
//
// ReadOnly and IncludePrivate decide what a connection may do with ads. A further set of
// requests manages the store itself, and HTCondor has two levels for that, neither of which
// implies the other: ADMINISTRATOR, held by the people who operate a daemon, and DAEMON, held
// by other daemons and by the processes a daemon runs. Every such request is classified here
// as operator maintenance (either level) or DAEMON-only, and its refusal names the levels that
// would have been accepted. Handlers consult these tables rather than testing the options
// directly, so the classification lives in one place.

// authLevel is the authorization a request needs.
type authLevel uint8

const (
	// needOperator admits ADMINISTRATOR or DAEMON: maintenance an operator runs on the store.
	needOperator authLevel = iota + 1
	// needDaemon admits DAEMON alone: requests that hand out, or change, what keeps secrets
	// from non-DAEMON peers, and the definitions and state of exporters, which are driven by
	// plugin processes the daemon runs.
	needDaemon
)

// String is the level as a refusal names it.
func (l authLevel) String() string {
	switch l {
	case needOperator:
		return "ADMINISTRATOR or DAEMON"
	case needDaemon:
		return "DAEMON"
	}
	return fmt.Sprintf("authLevel(%d)", uint8(l))
}

// authz is what one connection is authorized for beyond reading and writing ads.
type authz struct {
	daemon        bool // ServeOptions.Privileged
	administrator bool // ServeOptions.Administrator
}

// authz returns the connection's authorization beyond reading and writing ads.
func (o ServeOptions) authz() authz {
	return authz{daemon: o.Privileged, administrator: o.Administrator}
}

// has reports whether a holds level l.
func (a authz) has(l authLevel) bool {
	switch l {
	case needOperator:
		return a.daemon || a.administrator
	case needDaemon:
		return a.daemon
	}
	return false
}

// seesSystemKeys reports whether a connection's watches carry system-keyed records
// (CommitIdempotent's markers). Only a DAEMON peer -- a replica following the store -- gets
// them; scans and queries hide them from every session.
func (a authz) seesSystemKeys() bool { return a.daemon }

// requestLevels is the level each gated request needs, keyed by the subject its refusal names.
// The admin actions have their own table (adminActionLevels).
var requestLevels = map[string]authLevel{
	// Operator maintenance.
	"ConvertTableToMemory": needOperator,
	// An ADMINISTRATOR peer may snapshot only a table whose snapshot is sealed; see
	// streamSnapshot.
	"snapshot":                   needOperator,
	"restore":                    needOperator,
	"resetting query statistics": needOperator,

	// Exporter definitions carry sink configuration, which may hold broker credentials, and
	// their state is the checkpoint of an exporter plugin process the daemon runs.
	"CreateExporter":   needDaemon,
	"DropExporter":     needDaemon,
	"GetExporter":      needDaemon,
	"PutExporterState": needDaemon,
	"GetExporterState": needDaemon,
}

// adminActionLevels is the level each admin action needs: every action admin and archiveAdmin
// dispatch, mutable and archive tables together.
var adminActionLevels = map[string]authLevel{
	"index.add.categorical": needOperator,
	"index.add.value":       needOperator,
	"index.drop":            needOperator,
	"index.add.text":        needOperator,
	"index.drop.text":       needOperator,
	"index.reindex":         needOperator,
	"hot.add":               needOperator,
	"hot.refresh":           needOperator,
	"analyze":               needOperator,
	"compact":               needOperator,
	"rewrite":               needOperator,
	"codec.retrain":         needOperator,
	"schema.fit":            needOperator,
	"schema.groups":         needOperator,
	"schema.groups.agree":   needOperator,
	"schema.rebuild":        needOperator,
	"schema.require":        needOperator,
	"schema.require.add":    needOperator,
	"schema.require.drop":   needOperator,
	"timetravel.enable":     needOperator,
	"timetravel.disable":    needOperator,
	"retention.set":         needOperator,
	"rotate":                needOperator,
	"truncate":              needOperator,

	// encrypt.set decides which values are sealed, and a sealed value is withheld from every
	// non-DAEMON peer; backup.key hands out the key that opens every encrypted snapshot.
	"encrypt.set": needDaemon,
	"backup.key":  needDaemon,
}

// require returns the refusal for subject if a lacks need, else nil.
func (a authz) require(subject string, need authLevel) error {
	if a.has(need) {
		return nil
	}
	return fmt.Errorf("%s requires %s authorization", subject, need)
}

// authorize returns the refusal for a gated request if a lacks the level requestLevels gives
// it, else nil. A subject with no entry is refused: an unclassified request fails closed.
func (a authz) authorize(subject string) error {
	need, ok := requestLevels[subject]
	if !ok {
		return fmt.Errorf("%s has no authorization rule", subject)
	}
	return a.require(subject, need)
}

// authorizeAdmin returns the refusal for an admin action if a lacks the level it needs, else
// nil. An action with no entry needs operator level, so a peer below that is refused before it
// can learn which actions exist; an operator then gets the dispatch's "unknown admin action".
func (a authz) authorizeAdmin(action string) error {
	need, ok := adminActionLevels[action]
	if !ok {
		need = needOperator
	}
	return a.require(fmt.Sprintf("admin action %q", action), need)
}

// boundActing bounds the options a request acting for a user runs under (ServeOptions.Act) by its
// connection's own, whatever the embedder answered: never Privileged and never served private
// attributes through IncludePrivate (TableAccess's Decrypt still applies), ReadOnly when the
// connection is, and Administrator only when both are.
func boundActing(opts, conn *ServeOptions) {
	opts.Privileged = false
	opts.IncludePrivate = false
	opts.ReadOnly = opts.ReadOnly || conn.ReadOnly
	opts.Administrator = opts.Administrator && conn.Administrator
}
