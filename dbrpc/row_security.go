package dbrpc

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/db"
)

// Row-level security: TableAccess.Rows.
//
// The embedder decides which policies apply to a connection on a table, and binds each to the
// connection's identity (the policy text it hands over is a plain ClassAd expression over one
// row). This file combines them as PostgreSQL does -- per command, the permissive policies OR'd,
// the restrictive ones AND'd, and a row needs at least one permissive policy to pass -- and
// applies the result to every path that reads or writes the table's rows:
//
//   - a read conjoins the SELECT expression into the request's constraint before the store
//     plans it, so an equality the policy makes is an index probe like any other;
//   - the paths that carry no constraint (a watch, a match ranking, an ordered index, a
//     transaction lookup) evaluate it per row;
//   - a write is judged per key at Commit: the row it touches (USING) and the row it leaves
//     (WITH CHECK).
//
// A connection whose TableAccess(T).Rows is nil is not subject to row-level security on T.

// RowCommand is a set of the commands a row policy applies to.
type RowCommand uint8

// The commands. RowAll is FOR ALL.
const (
	RowSelect RowCommand = 1 << iota
	RowInsert
	RowUpdate
	RowDelete

	RowAll = RowSelect | RowInsert | RowUpdate | RowDelete
)

// String is the command as SQL names it.
func (c RowCommand) String() string {
	switch c {
	case RowSelect:
		return "SELECT"
	case RowInsert:
		return "INSERT"
	case RowUpdate:
		return "UPDATE"
	case RowDelete:
		return "DELETE"
	case RowAll:
		return "ALL"
	}
	var parts []string
	for _, x := range []RowCommand{RowSelect, RowInsert, RowUpdate, RowDelete} {
		if c&x != 0 {
			parts = append(parts, x.String())
		}
	}
	return strings.Join(parts, ", ")
}

// RowPolicy is one policy, bound to the connection's identity.
type RowPolicy struct {
	// Name identifies the policy in a refusal and in EXPLAIN.
	Name string
	// Restrictive policies are AND'd; the others (PERMISSIVE, the default) are OR'd.
	Restrictive bool
	// Commands are the commands the policy applies to.
	Commands RowCommand
	// Using is the ClassAd expression a row must satisfy to be read, updated or deleted; ""
	// when the policy has none, so it admits no row on that side.
	Using string
	// Check is the expression a row an INSERT or UPDATE leaves must satisfy; "" falls back to
	// Using, as PostgreSQL's WITH CHECK does.
	Check string
	// Invalid, when set, says why the policy cannot be applied (it failed the embedder's check
	// when it was loaded). Its commands then admit no row for this connection: a rule that
	// cannot be checked fails closed.
	Invalid string
}

// RowSecurity is row-level security on one table for one connection: the policies that apply
// to it there, bound to its identity.
//
// A RowSecurity is read-only once handed to dbrpc, and may be shared by every request and
// connection with the same identity (the embedder caches it per policy revision and identity).
type RowSecurity struct {
	Policies []RowPolicy
	// Note says, for EXPLAIN, who is subject and why: "acting as alice@example.org (not owner,
	// RLS enabled)".
	Note string
	// And, when set, is a further set every row must also pass. A read through a view is held to
	// the view's policies and its base table's; a session acting for a user to the service's
	// and the user's.
	And *RowSecurity

	once     sync.Once
	exprs    [nRowPhases]string
	compiled [nRowPhases]*classad.Expr
	bad      [nRowPhases]error
}

// rowPhase is what one check evaluates: which command's policies, on which side.
type rowPhase uint8

const (
	// phaseSelect: a row read (SELECT USING).
	phaseSelect rowPhase = iota
	// phaseInsert: a row an INSERT leaves (INSERT WITH CHECK).
	phaseInsert
	// phaseUpdateUsing: a row an UPDATE touches (UPDATE USING, and SELECT USING).
	phaseUpdateUsing
	// phaseUpdateCheck: a row an UPDATE leaves (UPDATE WITH CHECK).
	phaseUpdateCheck
	// phaseDelete: a row a DELETE removes (DELETE USING, and SELECT USING).
	phaseDelete

	nRowPhases
)

func (p rowPhase) String() string {
	switch p {
	case phaseSelect:
		return "select"
	case phaseInsert:
		return "insert"
	case phaseUpdateUsing, phaseUpdateCheck:
		return "update"
	case phaseDelete:
		return "delete"
	}
	return "?"
}

// rowFalse admits nothing.
const rowFalse = "false"

// exprFor is p's expression for cmd on the USING side, or the WITH CHECK side when check is set;
// "" when it has none there.
func (p *RowPolicy) exprFor(cmd RowCommand, check bool) string {
	if !check {
		if cmd == RowInsert {
			return "" // an INSERT reads no existing row
		}
		return p.Using
	}
	if p.Check != "" {
		return p.Check
	}
	if cmd == RowInsert && p.Commands == RowInsert {
		return "" // FOR INSERT takes only WITH CHECK
	}
	return p.Using
}

// combine is this set's own expression for cmd: the permissive policies OR'd, the restrictive
// AND'd onto them. A command with no permissive policy, or with an applicable policy that cannot
// be applied, admits nothing.
func (rs *RowSecurity) combine(cmd RowCommand, check bool) string {
	var perm, restr []string
	for i := range rs.Policies {
		p := &rs.Policies[i]
		if p.Commands&cmd == 0 {
			continue
		}
		if p.Invalid != "" {
			return rowFalse
		}
		e := strings.TrimSpace(p.exprFor(cmd, check))
		if e == "" {
			continue
		}
		if p.Restrictive {
			restr = append(restr, e)
		} else {
			perm = append(perm, e)
		}
	}
	if len(perm) == 0 {
		return rowFalse
	}
	var b strings.Builder
	if len(perm) == 1 {
		// One permissive policy is conjoined as written, so an equality it makes reaches the
		// planner as one: an index probe.
		b.WriteString("(" + perm[0] + ")")
	} else {
		// ClassAd's || is not a boolean OR over error: `error || true` is error. Each arm is
		// tested for exactly true, so a policy that errs on a row cannot hide one another admits.
		b.WriteString("(")
		for i, e := range perm {
			if i > 0 {
				b.WriteString(" || ")
			}
			b.WriteString("((" + e + ") =?= true)")
		}
		b.WriteString(")")
	}
	for _, e := range restr {
		// && is true exactly when both sides are, so restrictive policies conjoin as written.
		b.WriteString(" && (" + e + ")")
	}
	return b.String()
}

// own is this set's own expression for phase, without And.
func (rs *RowSecurity) own(phase rowPhase) string {
	switch phase {
	case phaseSelect:
		return rs.combine(RowSelect, false)
	case phaseInsert:
		return rs.combine(RowInsert, true)
	case phaseUpdateUsing:
		return conj(rs.combine(RowUpdate, false), rs.combine(RowSelect, false))
	case phaseUpdateCheck:
		return rs.combine(RowUpdate, true)
	case phaseDelete:
		return conj(rs.combine(RowDelete, false), rs.combine(RowSelect, false))
	}
	return rowFalse
}

// conj is a && b, short-circuiting the literal false.
func conj(a, b string) string {
	switch {
	case a == rowFalse || b == rowFalse:
		return rowFalse
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + " && " + b
}

func (rs *RowSecurity) build() {
	rs.once.Do(func() {
		for ph := range nRowPhases {
			e := rs.own(ph)
			for l := rs.And; l != nil; l = l.And {
				e = conj(e, l.own(ph))
			}
			rs.exprs[ph] = e
			rs.compiled[ph], rs.bad[ph] = classad.ParseExpr(e)
		}
	})
}

// Where is the expression a row must satisfy for phase, with every layer conjoined.
func (rs *RowSecurity) where(phase rowPhase) string {
	rs.build()
	return rs.exprs[phase]
}

// admits reports whether ad passes phase. A nil ad (no row) passes nothing. An expression
// that does not parse admits nothing.
func (rs *RowSecurity) admits(phase rowPhase, ad *classad.ClassAd) bool {
	if ad == nil {
		return false
	}
	rs.build()
	e := rs.compiled[phase]
	if e == nil || rs.bad[phase] != nil {
		return false
	}
	v := e.Eval(ad)
	if !v.IsBool() {
		return false
	}
	ok, err := v.BoolValue()
	return err == nil && ok
}

// refusal names, for a row that does not pass phase, the policy that stopped it: the first
// restrictive policy it fails, else the permissive ones none of which admitted it.
func (rs *RowSecurity) refusal(phase rowPhase, ad *classad.ClassAd) string {
	cmds, check := phaseCommands(phase)
	for l := rs; l != nil; l = l.And {
		for _, cmd := range cmds {
			var perm []string
			passed := false
			for i := range l.Policies {
				p := &l.Policies[i]
				if p.Commands&cmd == 0 {
					continue
				}
				if p.Invalid != "" {
					return "policy " + strconv.Quote(p.Name) + " cannot be applied (" + p.Invalid + ")"
				}
				e := p.exprFor(cmd, check)
				if e == "" {
					continue
				}
				ok := evalTrue(e, ad)
				if p.Restrictive && !ok {
					return "policy " + strconv.Quote(p.Name)
				}
				if !p.Restrictive {
					perm = append(perm, strconv.Quote(p.Name))
					passed = passed || ok
				}
			}
			switch {
			case len(perm) == 0:
				return "no " + cmd.String() + " policy admits it"
			case !passed && len(perm) == 1:
				return "policy " + perm[0]
			case !passed:
				return "policies " + strings.Join(perm, ", ")
			}
		}
	}
	return "policy"
}

// phaseCommands is the commands phase checks, and on which side.
func phaseCommands(phase rowPhase) ([]RowCommand, bool) {
	switch phase {
	case phaseInsert:
		return []RowCommand{RowInsert}, true
	case phaseUpdateUsing:
		return []RowCommand{RowUpdate, RowSelect}, false
	case phaseUpdateCheck:
		return []RowCommand{RowUpdate}, true
	case phaseDelete:
		return []RowCommand{RowDelete, RowSelect}, false
	}
	return []RowCommand{RowSelect}, false
}

func evalTrue(expr string, ad *classad.ClassAd) bool {
	e, err := classad.ParseExpr(expr)
	if err != nil || ad == nil {
		return false
	}
	v := e.Eval(ad)
	ok, err := v.BoolValue()
	return v.IsBool() && err == nil && ok
}

// stackRows is a held to both a and b; nil when neither applies.
func stackRows(a, b *RowSecurity) *RowSecurity {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	}
	top := &RowSecurity{Policies: a.Policies, Note: a.Note}
	cur := top
	for l := a.And; l != nil; l = l.And {
		cur.And = &RowSecurity{Policies: l.Policies, Note: l.Note}
		cur = cur.And
	}
	cur.And = b
	return top
}

// --- the request's scope ---

// rowScope is the row-level security of one request: for each table it reads, the set its rows
// are held to (nil when that table is not subject).
type rowScope struct {
	tables map[string]*RowSecurity
	// access and cat decide a table the request reads that the gate did not name (none should).
	access func(string) TableAccess
	cat    Catalog
	// private is ServeOptions.IncludePrivate: whether the session reads every table with the key.
	private bool
}

type rowScopeKey struct{}

// withRowScope returns ctx carrying scope; a nil scope returns ctx.
func withRowScope(ctx context.Context, scope *rowScope) context.Context {
	if scope == nil {
		return ctx
	}
	return context.WithValue(ctx, rowScopeKey{}, scope)
}

// rowsFor is the row-level security reading table is held to in a request served under ctx.
func rowsFor(ctx context.Context, table string) *RowSecurity {
	scope, _ := ctx.Value(rowScopeKey{}).(*rowScope)
	if scope == nil {
		return nil
	}
	if rs, ok := scope.tables[table]; ok {
		return rs
	}
	// Not named by the gate: decided now, the same way.
	return readRows(scope.access, scope.cat, table)
}

// scopedWhere is constraint held to the read policies of table: unchanged when the request is
// not subject to any.
func scopedWhere(ctx context.Context, table, constraint string) string {
	rs := rowsFor(ctx, table)
	if rs == nil {
		return constraint
	}
	return conjoinWhere(rs.where(phaseSelect), constraint)
}

// conjoinWhere is (policy) && (constraint), with an empty or match-all constraint dropped.
func conjoinWhere(policy, constraint string) string {
	c := strings.TrimSpace(constraint)
	if c == "" || unconstrained(c) {
		return policy
	}
	if policy == rowFalse {
		return rowFalse
	}
	return "(" + policy + ") && (" + c + ")"
}

// readRows is the row-level security a read of table is held to under access: the table's own,
// and, for a view, its base table's as well.
func readRows(access func(string) TableAccess, cat Catalog, table string) *RowSecurity {
	if access == nil {
		return nil
	}
	rs := access(table).Rows
	if vo, ok := cat.(viewOwner); ok {
		if v, ok := vo.View(table); ok {
			if base := v.Spec().BaseTable; base != "" && base != table {
				rs = stackRows(rs, access(base).Rows)
			}
		}
	}
	return rs
}

// rowScopeFor is the scope of a request reading tables under opts; nil when none of them is
// subject to row-level security.
func rowScopeFor(opts *ServeOptions, cat Catalog, tables []string) *rowScope {
	if opts.TableAccess == nil {
		return nil
	}
	var scope *rowScope
	for _, t := range tables {
		rs := readRows(opts.TableAccess, cat, t)
		if rs == nil {
			continue
		}
		if scope == nil {
			scope = &rowScope{tables: map[string]*RowSecurity{}, access: opts.TableAccess, cat: cat, private: opts.IncludePrivate}
		}
		scope.tables[t] = rs
	}
	if scope == nil {
		// Still carry the decider: a handler that reads a table the gate did not name must find
		// it decided rather than unscoped.
		return &rowScope{access: opts.TableAccess, cat: cat, private: opts.IncludePrivate}
	}
	return scope
}

// subject reports whether a request under ctx is held to row-level security on table.
func subject(ctx context.Context, table string) bool { return rowsFor(ctx, table) != nil }

// --- refusals ---

// rowPolicyMarker sits in a write refusal's message after the read-only prefix, so a new client
// can tell a row-policy refusal (ErrRowPolicy) from a table it may not write at all.
const rowPolicyMarker = "row-level security: "

// ErrRowPolicy reports a write refused because a row it touches or leaves does not pass the
// table's row-level security policies. It also matches ErrTableReadOnly, which is what a client
// that predates it sees. Nothing of the refused write was applied.
var ErrRowPolicy = errors.New("dbrpc: row-level security policy refused the row")

func isRowPolicyMsg(msg string) bool {
	return strings.HasPrefix(msg, readOnlyTablePrefix) && strings.Contains(msg, ": "+rowPolicyMarker)
}

// rowRefusal is the refusal of a write to table under rs: what (insert, update, delete), the key,
// and the policy that stopped it.
func rowRefusal(reqID uint64, table string, phase rowPhase, key string, rs *RowSecurity, ad *classad.ClassAd) []byte {
	what := rowPolicyMarker + rs.refusal(phase, ad) + " (" + phase.String()
	if key != "" {
		what += " of key " + strconv.Quote(key)
	}
	return respTableReadOnly(reqID, table, what+")")
}

// --- explain ---

// RowSecurityExplain is what EXPLAIN reports about the row-level security a read is held to.
type RowSecurityExplain struct {
	Table   string
	Command string
	Note    string `json:",omitempty"`
	// Policies are the policies the command combines, in order: each one's kind, name,
	// expression and how the planner can use it.
	Policies []RowPolicyExplain
	// Where is the expression conjoined into the request's constraint.
	Where string
}

// RowPolicyExplain is one policy's line in a RowSecurityExplain.
type RowPolicyExplain struct {
	Kind string // "permissive" or "restrictive"
	Name string
	Expr string
	// Use is "index <attr>" when the expression is an equality the planner can probe an index
	// with, "filter" otherwise; "not applied: <why>" for a policy that cannot be applied.
	Use string
}

// explainRows describes rs for a read of table.
func explainRows(table string, rs *RowSecurity) []RowSecurityExplain {
	var out []RowSecurityExplain
	for l := rs; l != nil; l = l.And {
		ex := RowSecurityExplain{Table: table, Command: "SELECT", Note: l.Note, Where: l.own(phaseSelect)}
		nPerm := 0
		for i := range l.Policies {
			p := &l.Policies[i]
			if p.Commands&RowSelect != 0 && !p.Restrictive && p.Using != "" {
				nPerm++
			}
		}
		for i := range l.Policies {
			p := &l.Policies[i]
			if p.Commands&RowSelect == 0 {
				continue
			}
			kind := "permissive"
			if p.Restrictive {
				kind = "restrictive"
			}
			pe := RowPolicyExplain{Kind: kind, Name: p.Name, Expr: p.Using}
			switch {
			case p.Invalid != "":
				pe.Use = "not applied: " + p.Invalid + " (the command admits no row)"
			case p.Using == "":
				pe.Use = "no USING expression (admits no row on reads)"
			case !p.Restrictive && nPerm > 1:
				pe.Use = "filter (one of several permissive policies)"
			default:
				pe.Use = probeUse(p.Using)
			}
			ex.Policies = append(ex.Policies, pe)
		}
		out = append(out, ex)
	}
	return out
}

// probeUse says how the planner can use expr: the attributes it compares with a literal by ==,
// among its top-level conjuncts, are index probes; the rest is a filter.
func probeUse(expr string) string {
	e, err := classad.ParseExpr(expr)
	if err != nil {
		return "filter"
	}
	var probes []string
	for _, c := range topConjuncts(e.AST(), nil) {
		if a, ok := equalityAttr(c); ok && !slices.Contains(probes, a) {
			probes = append(probes, a)
		}
	}
	if len(probes) == 0 {
		return "filter"
	}
	return "index " + strings.Join(probes, ", ") + " (equality) + residual"
}

// topConjuncts appends the operands of e's top-level && chain to out.
func topConjuncts(e ast.Expr, out []ast.Expr) []ast.Expr {
	switch n := e.(type) {
	case *ast.ParenExpr:
		return topConjuncts(n.Inner, out)
	case *ast.BinaryOp:
		if n.Op == "&&" {
			return topConjuncts(n.Right, topConjuncts(n.Left, out))
		}
	}
	return append(out, e)
}

// equalityAttr reports the attribute e compares with a literal by ==, when it is such a
// comparison.
func equalityAttr(e ast.Expr) (string, bool) {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			break
		}
		e = p.Inner
	}
	b, ok := e.(*ast.BinaryOp)
	if !ok || b.Op != "==" {
		return "", false
	}
	attr := func(x ast.Expr) (string, bool) {
		r, ok := x.(*ast.AttributeReference)
		if !ok {
			return "", false
		}
		return r.Name, r.Scope == ast.NoScope || r.Scope == ast.MyScope
	}
	lit := func(x ast.Expr) bool {
		switch x.(type) {
		case *ast.StringLiteral, *ast.IntegerLiteral, *ast.BooleanLiteral:
			return true
		}
		return false
	}
	if a, ok := attr(b.Left); ok && lit(b.Right) {
		return a, true
	}
	if a, ok := attr(b.Right); ok && lit(b.Left) {
		return a, true
	}
	return "", false
}

// unscopable names a table among tables that request o would read with no row-level security
// applied -- a snapshot copies the whole table, and diagnostics report values sampled from its
// rows -- when the request is held to policies there; "" when there is none.
func unscopable(o op, scope *rowScope, tables []string) (table, what string) {
	if scope == nil {
		return "", ""
	}
	switch o {
	case opSnapshot, opDiag:
	default:
		return "", ""
	}
	for _, t := range tables {
		if scope.tables[t] != nil {
			return t, o.String() + " under row-level security"
		}
	}
	return "", ""
}

// writeRows is the row-level security a write to table is held to in a request served under
// ctx: the table's own, not a view's (no session writes a view's rows).
func writeRows(ctx context.Context, table string) *RowSecurity {
	scope, _ := ctx.Value(rowScopeKey{}).(*rowScope)
	if scope == nil || scope.access == nil {
		return nil
	}
	return scope.access(table).Rows
}

// refuseCommitRows returns the refusal for committing st when a key it writes does not pass the
// row-level security of st's table, aborting st; nil means the commit may proceed.
//
// Each key is judged against its committed state now (the pre-image O) and what the
// transaction leaves (the post-image N): a key removed needs O to pass the DELETE policies, a
// key created needs N to pass the INSERT policies' WITH CHECK, and a key changed needs O to pass
// the UPDATE policies' USING and N their WITH CHECK. A key destroyed and written again in one
// transaction is judged as both a delete and an insert as well. One failing key fails the whole
// commit. Both images are read as the session reads them: with the key only when its reads are.
// See refuseCommitAccess for why the committed state read here is the one the write lands on.
func (sc *serverConn) refuseCommitRows(reqID uint64, st *serverTxn) []byte {
	ta := sc.opts.TableAccess
	if ta == nil || st.virtual {
		return nil
	}
	rs := ta(st.table).Rows
	if rs == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.wrote {
		return nil
	}
	refuse := func(b []byte) []byte {
		st.tx.Abort()
		return b
	}
	if st.touched == nil {
		return refuse(respTableReadOnly(reqID, st.table, rowPolicyMarker+"commit of writes not recorded per key"))
	}
	d, ok := sc.s.cat.Table(st.table)
	if !ok {
		return nil // the commit fails on its own
	}
	keys := make([]string, 0, len(st.touched))
	for k := range st.touched {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	probe := d.BeginRedacted()
	if st.priv {
		probe = d.Begin()
	}
	defer probe.Abort()
	for _, key := range keys {
		t := st.touched[key]
		old, existed := probe.LookupClassAd(key)
		cur, present := st.tx.LookupClassAd(key)
		type check struct {
			phase rowPhase
			ad    *classad.ClassAd
		}
		var checks []check
		switch {
		case existed && !present:
			checks = append(checks, check{phaseDelete, old})
		case !existed && present:
			checks = append(checks, check{phaseInsert, cur})
		case existed && present:
			if t&touchDestroy != 0 {
				checks = append(checks, check{phaseDelete, old}, check{phaseInsert, cur})
			}
			if t&touchWrite != 0 {
				checks = append(checks, check{phaseUpdateUsing, old}, check{phaseUpdateCheck, cur})
			}
		}
		for _, c := range checks {
			if !rs.admits(c.phase, c.ad) {
				return refuse(rowRefusal(reqID, st.table, c.phase, key, rs, c.ad))
			}
		}
	}
	return nil
}

// explainJSON is ex as JSON, with the row-level security a read under rs is held to beside it
// (RowSecurity), which a client that predates it does not read.
func explainJSON(ex db.QueryExplain, table string, rs *RowSecurity) ([]byte, error) {
	data, err := json.Marshal(ex)
	if err != nil || rs == nil {
		return data, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	rows, err := json.Marshal(explainRows(table, rs))
	if err != nil {
		return nil, err
	}
	m["RowSecurity"] = rows
	return json.Marshal(m)
}

// ExplainTableRows is ExplainTable that also returns the row-level security the read is held
// to, one entry per layer (a view's and its base table's, or an acting session's user's and
// service's); none when the session is not subject to any.
func (c *Client) ExplainTableRows(ctx context.Context, table, constraint string) (*db.QueryExplain, []RowSecurityExplain, error) {
	status, body, err := c.callCtx(ctx, func(id uint64) []byte {
		return putStr(putStr(req(id, opExplain), table), constraint)
	})
	if err != nil {
		return nil, nil, err
	}
	if status != stOK {
		return nil, nil, statusErr(status, body)
	}
	text := []byte(body.str())
	var ex db.QueryExplain
	if err := json.Unmarshal(text, &ex); err != nil {
		return nil, nil, err
	}
	var extra struct{ RowSecurity []RowSecurityExplain }
	if err := json.Unmarshal(text, &extra); err != nil {
		return nil, nil, err
	}
	return &ex, extra.RowSecurity, nil
}

// decryptOnCtx reports whether a request under ctx reads table with the key: fallback when ctx
// carries no scope.
func decryptOnCtx(ctx context.Context, table string, fallback bool) bool {
	scope, _ := ctx.Value(rowScopeKey{}).(*rowScope)
	if scope == nil || scope.access == nil {
		return fallback
	}
	return scope.private || scope.access(table).Decrypt
}

// checkDerivedRows judges the rows a server-side INSERT ... SELECT will write into target (d)
// under rs, before any is written: each row's key is derived from the target's PRIMARY KEY as the
// write derives it; a key the target holds is an update (its row must pass the UPDATE policies'
// USING, the new row their WITH CHECK), any other an insert (the INSERT policies' WITH CHECK). A
// row whose key cannot be derived is left for the write to refuse. Returns the refusal, or nil.
func checkDerivedRows(reqID uint64, target string, d *db.DB, ads []*classad.ClassAd, rs *RowSecurity, priv bool) []byte {
	pk := d.PrimaryKey()
	probe := d.BeginRedacted()
	if priv {
		probe = d.Begin()
	}
	defer probe.Abort()
	for _, ad := range ads {
		key, err := db.DeriveKey(ad, pk)
		if err != nil || len(pk) == 0 {
			continue
		}
		if old, ok := probe.LookupClassAd(key); ok {
			if !rs.admits(phaseUpdateUsing, old) {
				return rowRefusal(reqID, target, phaseUpdateUsing, key, rs, old)
			}
			if !rs.admits(phaseUpdateCheck, ad) {
				return rowRefusal(reqID, target, phaseUpdateCheck, key, rs, ad)
			}
			continue
		}
		if !rs.admits(phaseInsert, ad) {
			return rowRefusal(reqID, target, phaseInsert, key, rs, ad)
		}
	}
	return nil
}

// copyProjection is the row a row copy stores for src (db's projectRow): the named attributes
// renamed, as stored, absent and undefined ones left out; the whole ad when none are named.
func copyProjection(src *classad.ClassAd, attrs, names []string) *classad.ClassAd {
	if len(attrs) == 0 {
		return src
	}
	out := classad.New()
	for i, a := range attrs {
		expr, ok := src.Lookup(a)
		if !ok || expr == nil || strings.EqualFold(strings.TrimSpace(expr.String()), "undefined") {
			continue
		}
		out.InsertExpr(names[i], expr)
	}
	return out
}

// scopeJoin holds every arm of spec to the read policies of its table: each side's constraint
// is conjoined with them, so a row its table's policies do not admit takes no part in the join.
func scopeJoin(ctx context.Context, spec *db.JoinSpec) {
	side := func(s *db.JoinSide) {
		if s.Table == "" || rowsFor(ctx, s.Table) == nil {
			return
		}
		s.Constraint = scopedWhere(ctx, s.Table, s.Constraint)
	}
	side(&spec.Left)
	side(&spec.Right)
	if len(spec.Steps) > 0 {
		spec.Steps = slices.Clone(spec.Steps)
		for i := range spec.Steps {
			side(&spec.Steps[i].Side)
		}
	}
}
