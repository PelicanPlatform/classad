package dbrpc

import (
	"context"
	"errors"
	"strings"
	"sync"
)

// Acting identities: a connection authenticated as a service runs requests as one of its users,
// PostgreSQL's SET ROLE. The embedder decides whether the service may act as the user and what
// such a request may do (ServeOptions.Act); dbrpc serves the request under those options, on a
// view of the connection that shares its transport, watches and streams.
//
// Two ways to name the user, both of them opcodes, so a server that predates them refuses them
// (it answers an unknown opcode as a bad request) rather than serving the request as the service:
//
//   - opSetRole sets or clears the connection's acting identity: every later request runs as it;
//   - opAs wraps one request: [user][op u8][body], so a pooled connection can serve concurrent
//     requests for different users.
//
// A request acting for a user is never served private attributes through IncludePrivate and is
// never Privileged; whatever the embedder returns, its options are bounded by the connection's
// own (ReadOnly, Administrator). A transaction is used only under the identity that began it.

// FeatActingUser is opSetRole and opAs. Postdates advertisement, so silence is a no, and the
// client refuses to send either to a server that did not advertise it.
const FeatActingUser Feature = "actinguser"

// ErrActingUserUnsupported is returned by SetRole and by a request made with WithActingUser
// against a server that did not advertise FeatActingUser. The request is not sent: served by a
// server that ignores the user, it would run with the service's own rights.
var ErrActingUserUnsupported = errors.New("dbrpc: the server does not support acting for a user (an older server); the request was not sent")

// ErrActingUserRefused reports that the server would not let this connection act for the user.
// It arrives as a *ServerError.
var ErrActingUserRefused = errors.New("dbrpc: acting for the user was refused")

// actingRefusedPrefix opens the message of an acting refusal.
const actingRefusedPrefix = "acting user refused: "

// maxActingViews bounds the views a connection keeps, by user. Past it they are dropped and
// rebuilt on demand: a view is a cache of the embedder's decision, not state.
const maxActingViews = 64

// actingState is a connection's acting identity and its views.
type actingState struct {
	mu    sync.Mutex
	role  string
	views map[string]*serverConn
}

type actingKey struct{}

// WithActingUser returns ctx under which each request a Client sends runs as user: the server
// checks the connection's identity may act for user and serves the request under the rights
// the two have in common. An empty user removes it.
//
// A client sends it only to a server that advertised FeatActingUser; otherwise the call fails
// with ErrActingUserUnsupported and nothing is sent.
func WithActingUser(ctx context.Context, user string) context.Context {
	return context.WithValue(ctx, actingKey{}, user)
}

// ActingUserFromContext returns the user WithActingUser set on ctx.
func ActingUserFromContext(ctx context.Context) (string, bool) {
	u, ok := ctx.Value(actingKey{}).(string)
	return u, ok && u != ""
}

// SetRole makes every later request on this connection run as user, until ResetRole. It fails
// with ErrActingUserRefused when the server will not let this connection act for user, and with
// ErrActingUserUnsupported, sending nothing, when the server did not advertise FeatActingUser.
func (c *Client) SetRole(ctx context.Context, user string) error {
	if user == "" {
		return errors.New("dbrpc: SetRole needs a user; ResetRole returns to the connection's own identity")
	}
	return c.setRole(ctx, user)
}

// ResetRole returns this connection to its own identity.
func (c *Client) ResetRole(ctx context.Context) error { return c.setRole(ctx, "") }

func (c *Client) setRole(ctx context.Context, user string) error {
	if c.Supports(FeatActingUser) != SupportYes {
		return ErrActingUserUnsupported
	}
	// The role is the connection's, not this request's: never wrapped in an acting request.
	ctx = WithActingUser(ctx, "")
	status, body, err := c.callCtx(ctx, func(id uint64) []byte {
		return putStr(req(id, opSetRole), user)
	})
	if err != nil {
		return err
	}
	if status != stOK {
		return statusErr(status, body)
	}
	return nil
}

// wrapActing is frame (a complete request frame with no extension block) as an opAs request
// naming user.
func wrapActing(frame []byte, user string) []byte {
	out := make([]byte, 0, len(frame)+len(user)+8)
	out = append(out, frame[:8]...) // the request id
	out = append(out, byte(opAs))
	out = putStr(out, user)
	out = append(out, frame[8]) // the request's own op
	return append(out, frame[9:]...)
}

// actingFrame applies ctx's acting user to frame, or refuses it.
func (c *Client) actingFrame(ctx context.Context, frame []byte) ([]byte, error) {
	user, ok := ActingUserFromContext(ctx)
	if !ok {
		return frame, nil
	}
	o, ok := frameOp(frame)
	if !ok || isRestoreOp(o) || o == opCancel || o == opSetRole {
		return frame, nil // the connection's own, never a user's
	}
	if c.Supports(FeatActingUser) != SupportYes {
		return nil, ErrActingUserUnsupported
	}
	return wrapActing(frame, user), nil
}

// unwrapActing reads an opAs request's user and inner op from body. ok is false for a malformed
// one, or one wrapping an op that is the connection's own.
func unwrapActing(body *reader) (user string, inner op, ok bool) {
	user = body.str()
	inner = op(body.u8())
	if body.err != nil || user == "" {
		return "", 0, false
	}
	switch {
	case isRestoreOp(inner), inner == opCancel, inner == opAs, inner == opSetRole:
		return "", 0, false
	}
	return user, inner, true
}

// actingView is the connection the request runs on: a view acting for the user ext names, or
// the connection's role, or sc itself (nil). refused is the frame refusing the request.
func (sc *serverConn) actingView(reqID uint64, o op, ext frameExt) (view *serverConn, refused []byte) {
	user := ext.acting
	if user == "" && o != opSetRole {
		sc.acts.mu.Lock()
		user = sc.acts.role
		sc.acts.mu.Unlock()
	}
	if user == "" {
		return nil, nil
	}
	v, err := sc.view(user)
	if err != nil {
		return nil, respErr(reqID, actingRefusedPrefix+err.Error())
	}
	return v, nil
}

// view is the connection acting for user, built from ServeOptions.Act and kept.
func (sc *serverConn) view(user string) (*serverConn, error) {
	root := sc.self()
	root.acts.mu.Lock()
	if v := root.acts.views[user]; v != nil {
		root.acts.mu.Unlock()
		return v, nil
	}
	root.acts.mu.Unlock()
	if root.opts.Act == nil {
		return nil, errors.New("this server does not act for users on this connection")
	}
	opts, err := root.opts.Act(user)
	if err != nil {
		return nil, err
	}
	// Never more than the connection itself, whatever the embedder answered.
	opts.Privileged = false
	opts.IncludePrivate = false
	opts.ReadOnly = opts.ReadOnly || root.opts.ReadOnly
	opts.Administrator = opts.Administrator && root.opts.Administrator
	opts.Act = nil
	opts.Peer = root.opts.Peer
	if opts.QueryLog == nil {
		opts.QueryLog = root.opts.QueryLog
	}
	if opts.TraceRequest == nil {
		opts.TraceRequest = root.opts.TraceRequest
	}
	v := &serverConn{connState: root.connState, s: root.s, ctx: root.ctx, opts: opts, write: root.write,
		root: root, acting: user}
	v.qlog = root.s.actingQueryLogger(opts, user)
	root.acts.mu.Lock()
	defer root.acts.mu.Unlock()
	if root.acts.views == nil || len(root.acts.views) >= maxActingViews {
		root.acts.views = map[string]*serverConn{}
	}
	if prev := root.acts.views[user]; prev != nil {
		return prev, nil
	}
	root.acts.views[user] = v
	return v, nil
}

// setRole answers opSetRole: an empty user returns the connection to its own identity.
func (sc *serverConn) setRole(reqID uint64, body *reader) []byte {
	user := body.str()
	if body.err != nil {
		return respBad(reqID)
	}
	root := sc.self()
	if user != "" {
		if _, err := root.view(user); err != nil {
			return respErr(reqID, actingRefusedPrefix+err.Error())
		}
	}
	root.acts.mu.Lock()
	root.acts.role = user
	root.acts.mu.Unlock()
	return resp(reqID, stOK)
}

// actingQueryLogger is queryLogger for a view acting for user: each record names the connection's
// identity as User and the user as ActingUser.
func (s *Server) actingQueryLogger(opts ServeOptions, user string) func(QueryLog) {
	inner := s.queryLogger(opts)
	return func(q QueryLog) {
		q.ActingUser = user
		inner(q)
	}
}

func isActingRefusedMsg(msg string) bool { return strings.HasPrefix(msg, actingRefusedPrefix) }

// self is the connection sc is, or is a view of.
func (sc *serverConn) self() *serverConn {
	if sc.root != nil {
		return sc.root
	}
	return sc
}
