package dbrpc

// Consistent-HA write routing. In a raft-replicated deployment the local store must not be
// written directly by clients -- every write goes through the consensus log so all replicas
// apply it identically. A Server configured with a propose hook accumulates each committing
// transaction's mutations and hands them to the hook on commit (instead of committing the
// local transaction); the hook proposes them to raft, whose FSM is the store's sole writer.

// WriteKind identifies a buffered mutation. The values match the semantics of the qmgmt /
// classad-log operations, so the hook can translate a batch 1:1 into a raft mutation batch.
type WriteKind uint8

const (
	WriteNewClassAd      WriteKind = iota // store Value (old-ClassAd text), or Wire when set, under Key
	WriteDestroyClassAd                   // remove Key
	WriteSetAttribute                     // set Key's attribute Name to expression Value
	WriteDeleteAttribute                  // remove Key's attribute Name
)

// WriteOp is one buffered mutation from a transaction, ready to be proposed to consensus.
type WriteOp struct {
	Kind        WriteKind
	Key         string
	Name, Value string
	// Wire is a WriteNewClassAd's ad as a self-contained wire record (wire.EncodeInline), set when
	// the client wrote it in wire form (NewClassAdWire, NewClassAdBatchWire), which reaches only a
	// hook set with SetProposeHookWire. Value then holds the same ad as old-ClassAd text, which loses
	// what that text cannot hold -- a string holding a newline, for one -- so the hook applies Wire.
	Wire []byte
}

// ProposeFunc applies a committing transaction's ops to the replicated store via consensus.
// table is the transaction's table; ops preserve issue order. It returns nil on a
// quorum-committed apply, or an error (e.g. not-the-leader) that is surfaced to the client.
type ProposeFunc func(table string, ops []WriteOp) error

// SetProposeHook routes committing writes through fn (raft) instead of the local store. Call
// once before serving. Passing nil restores direct local commits (the default). When set,
// the server is otherwise read-only against its local store: the hook is the sole writer.
//
// A hook set here is given each NewClassAd as old-ClassAd text (WriteOp.Value) and is taken not to
// apply WriteOp.Wire, so while it is set the server neither advertises nor accepts the wire-form
// NewClassAd writes: one would be acknowledged and then replicated as text that cannot hold it. A
// hook that applies Wire when present is set with SetProposeHookWire.
func (s *Server) SetProposeHook(fn ProposeFunc) { s.propose, s.proposeWire = fn, false }

// SetProposeHookWire is SetProposeHook for a hook that applies WriteOp.Wire, when present, in place
// of WriteOp.Value: the wire-form NewClassAd writes are then advertised and accepted.
func (s *Server) SetProposeHookWire(fn ProposeFunc) { s.propose, s.proposeWire = fn, fn != nil }

// acceptsWireNewAds reports whether this server takes the wire-form NewClassAd writes: always,
// unless a propose hook that cannot replicate them is set.
func (s *Server) acceptsWireNewAds() bool { return s.propose == nil || s.proposeWire }
