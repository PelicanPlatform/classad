package dbrpc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// actingFixture: the rls fixture's tables, a "service" connection that may act for alice (held
// to rlsPolicies on jobs) and for bob (no SELECT on jobs), and is refused for anyone else.
type actingFixture struct {
	*rlsFixture
	svc   *Client
	mu    sync.Mutex
	acts  []string // users Act was asked about
	allow map[string]bool
}

func newActingFixture(t *testing.T, svcOpts ServeOptions) *actingFixture {
	t.Helper()
	f := &actingFixture{rlsFixture: newRLSFixture(t), allow: map[string]bool{"alice@x": true, "bob@x": true}}
	svcOpts.Act = f.actHook()
	f.svc = f.serve(t, svcOpts)
	return f
}

func TestActingUserConfinesReads(t *testing.T) {
	// The service itself reads everything, private attributes included.
	f := newActingFixture(t, ServeOptions{IncludePrivate: true})
	ctx := context.Background()

	all, err := f.svc.QueryTable(ctx, "jobs", "true", 0)
	if err != nil || len(all) != 60 || !strings.Contains(all[0], privateSecret) {
		t.Fatalf("service read: %d rows, err %v", len(all), err)
	}

	// Per request: alice's answer is exactly the visible copy, with no private attribute.
	alice := WithActingUser(ctx, "alice@x")
	got, err := f.svc.QueryTable(alice, "jobs", "true", 0)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := f.full.QueryTable(ctx, "jobs_vis", "true", 0)
	if g, w := keysOf(t, got), keysOf(t, want); fmt.Sprint(g) != fmt.Sprint(w) {
		t.Fatalf("acting for alice: got %v, want %v", g, w)
	}
	for _, row := range got {
		if strings.Contains(row, privateSecret) {
			t.Fatal("an acting request was served a private attribute through the service's IncludePrivate")
		}
	}
	// bob holds no SELECT on jobs.
	if _, ierr := f.svc.QueryTable(WithActingUser(ctx, "bob@x"), "jobs", "true", 0); !errors.Is(ierr, ErrTableNotReadable) {
		t.Fatalf("acting for bob: %v, want ErrTableNotReadable", ierr)
	}
	// A user the service may not act for is refused, naming the reason.
	_, err = f.svc.QueryTable(WithActingUser(ctx, "eve@x"), "jobs", "true", 0)
	if !errors.Is(err, ErrActingUserRefused) || !strings.Contains(err.Error(), "may not act for eve@x") {
		t.Fatalf("acting for eve: %v, want ErrActingUserRefused", err)
	}
	// Concurrent requests for different users on one connection each get their own answer.
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			user := []string{"alice@x", "bob@x"}[i%2]
			rows, err := f.svc.QueryTable(WithActingUser(ctx, user), "jobs", "true", 0)
			switch {
			case user == "alice@x" && (err != nil || len(rows) != len(want)):
				errs <- fmt.Errorf("alice: %d rows, %v", len(rows), err)
			case user == "bob@x" && !errors.Is(err, ErrTableNotReadable):
				errs <- fmt.Errorf("bob: %v", err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestSetRole(t *testing.T) {
	f := newActingFixture(t, ServeOptions{IncludePrivate: true})
	ctx := context.Background()
	if err := f.svc.SetRole(ctx, "eve@x"); !errors.Is(err, ErrActingUserRefused) {
		t.Fatalf("SetRole eve: %v", err)
	}
	if err := f.svc.SetRole(ctx, "alice@x"); err != nil {
		t.Fatal(err)
	}
	got, err := f.svc.QueryTable(ctx, "jobs", "true", 0)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := f.full.QueryTable(ctx, "jobs_vis", "true", 0)
	if len(got) != len(want) {
		t.Fatalf("after SetRole: %d rows, want %d", len(got), len(want))
	}
	// A per-request user overrides the role.
	if _, ierr := f.svc.QueryTable(WithActingUser(ctx, "bob@x"), "jobs", "true", 0); !errors.Is(ierr, ErrTableNotReadable) {
		t.Fatalf("per-request bob under alice's role: %v", ierr)
	}
	// A transaction begun as alice is not there for the service, nor for bob.
	tx, err := f.svc.BeginTable(ctx, "jobs")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.ResetRole(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := tx.LookupClassAd(ctx, "j03"); err == nil || !strings.Contains(err.Error(), "no such transaction") {
		t.Fatalf("a transaction begun acting, used as the service: %v", err)
	}
	if _, _, err := tx.LookupClassAd(WithActingUser(ctx, "bob@x"), "j03"); err == nil {
		t.Fatal("a transaction begun for alice served bob")
	}
	if _, ok, err := tx.LookupClassAd(WithActingUser(ctx, "alice@x"), "j03"); err != nil || !ok {
		t.Fatalf("the transaction as alice: ok=%v err=%v", ok, err)
	}
	all, _ := f.svc.QueryTable(ctx, "jobs", "true", 0)
	if len(all) != 60 {
		t.Fatalf("after ResetRole: %d rows, want 60", len(all))
	}
}

func TestActingBounds(t *testing.T) {
	// A read-only service stays read-only acting, whatever Act answers; an acting request is
	// never Privileged.
	f := newActingFixture(t, ServeOptions{ReadOnly: true})
	ctx := WithActingUser(context.Background(), "alice@x")
	tx, err := f.svc.BeginTable(ctx, "jobs")
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.NewClassAd(ctx, "x", rlsRow{key: "x", owner: "alice"}.text()); err == nil || !strings.Contains(err.Error(), "read-only connection") {
		t.Fatalf("a write acting through a read-only service: %v", err)
	}
	_ = tx.Abort(ctx)
}

func TestActingUserNeedsAdvertisement(t *testing.T) {
	f := newRLSFixture(t)
	var feats []Feature
	for _, x := range serverFeatures {
		if x != FeatActingUser {
			feats = append(feats, x)
		}
	}
	cconn, sconn := netPipe()
	go func() { _ = f.s.ServeConnOpts(sconn, ServeOptions{}) }()
	c := NewClient(cconn, WithPeerSessionAttrs(sessionAttrsFor(feats)))
	defer c.Close()
	ctx := context.Background()
	if _, err := c.QueryTable(WithActingUser(ctx, "alice@x"), "jobs", "true", 0); !errors.Is(err, ErrActingUserUnsupported) {
		t.Fatalf("acting request to a server that did not advertise it: %v", err)
	}
	if err := c.SetRole(ctx, "alice@x"); !errors.Is(err, ErrActingUserUnsupported) {
		t.Fatalf("SetRole to a server that did not advertise it: %v", err)
	}
	// Without the user the same client reads as itself.
	if _, err := c.QueryTable(ctx, "jobs", "true", 0); err != nil {
		t.Fatal(err)
	}
}

// TestUnknownOpcodeIsRefused: what a server from before opAs does with one -- it does not know the
// opcode, so it answers a bad request and runs nothing. A server with no Act refuses as well.
func TestUnknownOpcodeIsRefused(t *testing.T) {
	f := newRLSFixture(t)
	ctx := context.Background()
	inner := putStr(putI32(putStr(req(0, opQuery), "jobs"), 0), "true")
	unknown := append([]byte(nil), wrapActing(inner, "alice@x")...)
	unknown[8] = 0x7e // an opcode no server defines
	status, _, err := f.full.callCtx(ctx, func(id uint64) []byte {
		b := append([]byte(nil), unknown...)
		putU64At(b, id)
		return b
	})
	if err != nil || status != stBadReq {
		t.Fatalf("an unknown opcode: status %d err %v, want stBadReq", status, err)
	}
	// f.full has no Act: an acting request is refused, not served as the connection.
	if _, err := f.full.QueryTable(WithActingUser(ctx, "alice@x"), "jobs", "true", 0); !errors.Is(err, ErrActingUserRefused) {
		t.Fatalf("acting request without Act: %v", err)
	}
}

func putU64At(b []byte, v uint64) {
	for i := range 8 {
		b[i] = byte(v >> (8 * i))
	}
}

func TestActingQueryLog(t *testing.T) {
	var mu sync.Mutex
	var logs []QueryLog
	f := newActingFixture(t, ServeOptions{Peer: "svc@x", QueryLog: func(q QueryLog) {
		mu.Lock()
		logs = append(logs, q)
		mu.Unlock()
	}})
	ctx := WithActingUser(context.Background(), "alice@x")
	if _, err := f.svc.QueryTable(ctx, "jobs", "true", 0); err != nil {
		t.Fatal(err)
	}
	// The log is written once the last frame is out, which may be after the client has it.
	for range 200 {
		mu.Lock()
		n := len(logs)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(logs) != 1 || logs[0].User != "svc@x" || logs[0].ActingUser != "alice@x" {
		t.Fatalf("query log = %+v", logs)
	}
}

// actHook is the service connection's Act: alice held to rlsPolicies, bob with no SELECT on jobs,
// anyone else refused. Its answer is deliberately too wide; dbrpc must bound it.
func (f *actingFixture) actHook() func(string) (ServeOptions, error) {
	return func(user string) (ServeOptions, error) {
		f.mu.Lock()
		f.acts = append(f.acts, user)
		ok := f.allow[user]
		f.mu.Unlock()
		if !ok {
			return ServeOptions{}, fmt.Errorf("service may not act for %s", user)
		}
		// The embedder's answer is deliberately too wide: dbrpc must bound it.
		opts := ServeOptions{IncludePrivate: true, Privileged: true, Administrator: true}
		switch user {
		case "alice@x":
			opts.TableAccess = f.rules.get
		case "bob@x":
			opts.TableAccess = func(table string) TableAccess {
				if table == "jobs" {
					return TableAccess{}
				}
				return fullTableAccess
			}
		}
		return opts, nil
	}
}
