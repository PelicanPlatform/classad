package dbrpc

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/db"
)

// The early-stop path of every client stream that does not hand rows to a yield: the only way
// such a caller stops early is its context ending, and when it does the stream must be cancelled
// at the server and still end exactly once.

const cancelOpsRows = 5000

// cancelOpsCatalog holds everything the stream ops read: a table t of cancelOpsRows ads, a table u
// keyed the same way to join against, an archive h with the same rows, and a small match set.
func cancelOpsCatalog(t *testing.T) *db.Catalog {
	t.Helper()
	cat, err := db.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	arch, err := cat.CreateArchiveTable("h", db.ArchiveConfig{})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"t", "u"} {
		d, err := cat.CreateTable(name)
		if err != nil {
			t.Fatal(err)
		}
		tx := d.Begin()
		for i := range cancelOpsRows {
			ad := classad.New()
			ad.InsertAttr("ClusterId", int64(i))
			ad.InsertAttrString("Owner", fmt.Sprintf("user%03d", i%100))
			tx.NewClassAd(fmt.Sprintf("k%06d", i), ad)
			if name == "t" {
				if err := arch.Append(ad); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	// Every job matches every slot, so a match streams one row per job.
	for name, text := range map[string]string{
		"machines": "Key = %q\nCpus = 8\nRequirements = true",
		"jobs":     "Key = %q\nRequestCpus = 1\nRequirements = TARGET.Cpus >= RequestCpus\nRank = TARGET.Cpus",
	} {
		d, err := cat.CreateTable(name)
		if err != nil {
			t.Fatal(err)
		}
		tx := d.Begin()
		for i := range 300 {
			key := fmt.Sprintf("%s%04d", name, i)
			ad, err := classad.ParseOld(fmt.Sprintf(text, key))
			if err != nil {
				t.Fatal(err)
			}
			tx.NewClassAd(key, ad)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	return cat
}

// cancelSentFor reports whether the client sent a cancel naming request id.
func (m *clientMeter) cancelSentFor(id uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, f := range m.frames {
		if o, ok := frameOp(f); ok && o == opCancel && len(f) >= 17 && binary.LittleEndian.Uint64(f[9:17]) == id {
			return true
		}
	}
	return false
}

// waitEnded waits for the server's write of request id's terminator to return. The client can
// read the terminator before that write returns, so a released stream is not yet a counted one.
func (f *cancelFixture) waitEnded(t *testing.T, id uint64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for f.server.count(id, stStreamEnd) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
}

// stopOnFirstRow runs a stream op under a context that ends once the server has written the
// op's first stream frame. The gate holds the second until a cancel arrives, so the op is
// necessarily mid-stream when its context ends.
func stopOnFirstRow(t *testing.T, f *cancelFixture, run func(ctx context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- run(ctx) }()
	var id uint64
	select {
	case id = <-f.server.first:
	case err := <-errc:
		t.Fatalf("the op returned %v before its first row", err)
	case <-time.After(30 * time.Second):
		t.Fatal("no row was written")
	}
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the op did not return after its context ended")
	}
	f.waitReleased(t)
	f.waitEnded(t, id)
	if !f.client.cancelSentFor(id) {
		t.Error("no cancel was sent for the stream")
	}
	if ends, errs := f.server.count(id, stStreamEnd), f.server.count(id, stErr); ends != 1 || errs != 0 {
		t.Errorf("the stream ended with %d terminators and %d error frames; want 1 and 0", ends, errs)
	}
}

func TestCancelOnContextEndEveryOp(t *testing.T) {
	f := serveCancel(t, cancelOpsCatalog(t), nil, 1)
	join := db.JoinSpec{
		Kind:  db.JoinInner,
		Left:  db.JoinSide{Table: "t", Alias: "a"},
		Right: db.JoinSide{Table: "u", Alias: "b"},
		Cond:  []string{"a.ClusterId == b.ClusterId"},
		Equi:  []db.JoinEqui{{Left: "ClusterId", Right: "ClusterId"}},
	}
	byCluster := []AggSpec{{Func: db.AggCount, Arg: "*"}}
	ops := []struct {
		name string
		run  func(ctx context.Context) error
	}{
		{"QueryTable", func(ctx context.Context) error {
			_, err := f.c.QueryTable(ctx, "t", "true", 0)
			return err
		}},
		{"MatchSorted", func(ctx context.Context) error {
			_, err := f.c.MatchSortedTable(ctx, "machines", "Requirements = true\nRank = TARGET.Cpus", 0)
			return err
		}},
		{"MatchTables", func(ctx context.Context) error {
			_, err := f.c.MatchTables(ctx, "jobs", "machines", "Key", "", "", 0, nil)
			return err
		}},
		{"Aggregate", func(ctx context.Context) error {
			_, err := f.c.AggregateTable(ctx, "t", "true", []string{"ClusterId"}, byCluster)
			return err
		}},
		{"AggregateBucketed", func(ctx context.Context) error {
			_, err := f.c.AggregateBucketedTable(ctx, "t", "true", []GroupCol{{Attr: "ClusterId", BucketWidth: 1}}, byCluster)
			return err
		}},
		{"ArchiveAggregate", func(ctx context.Context) error {
			_, err := f.c.ArchiveAggregate(ctx, "h", "true", []string{"ClusterId"}, byCluster)
			return err
		}},
		{"TopKRows", func(ctx context.Context) error {
			_, err := f.c.TopKRowsPerGroupTable(ctx, "t", "true", TopKRowsSpec{
				GroupCols: []GroupCol{{Attr: "ClusterId"}}, OrderBy: db.OrderOne("ClusterId", false), K: 1,
				Attrs: []string{"ClusterId", "Owner"},
			})
			return err
		}},
		{"JoinWire", func(ctx context.Context) error {
			return f.c.JoinWire(ctx, JoinRequest{Spec: join}, false, func([]byte) bool { return true })
		}},
		{"JoinAggregate", func(ctx context.Context) error {
			_, err := f.c.JoinAggregate(ctx, JoinAggRequest{Spec: db.JoinAggSpec{
				Join: join, GroupCols: []db.GroupCol{{Attr: "a.ClusterId"}}, Aggs: []db.AggSpec{{Func: db.AggCount, Arg: "*"}},
			}})
			return err
		}},
		{"QueryRawWire", func(ctx context.Context) error {
			return f.c.QueryRawWireStream(ctx, "t", "true", []string{"ClusterId", "Owner"}, 0, false, func([]byte) bool { return true })
		}},
		{"QueryValues", func(ctx context.Context) error {
			return f.c.QueryValuesStream(ctx, "t", "true", []string{"ClusterId", "Owner"}, 0, false, func(*ValueBatch) bool { return true })
		}},
	}
	for _, o := range ops {
		t.Run(o.name, func(t *testing.T) { stopOnFirstRow(t, f, o.run) })
	}

	// The wire join also stops from its yield.
	t.Run("JoinWire/yield", func(t *testing.T) {
		if err := f.c.JoinWire(context.Background(), JoinRequest{Spec: join}, false, func([]byte) bool { return false }); err != nil {
			t.Fatal(err)
		}
		id := f.client.lastStream()
		f.waitReleased(t)
		f.waitEnded(t, id)
		if !f.client.cancelSentFor(id) {
			t.Error("no cancel was sent for the stream")
		}
		if ends, errs := f.server.count(id, stStreamEnd), f.server.count(id, stErr); ends != 1 || errs != 0 {
			t.Errorf("the stream ended with %d terminators and %d error frames; want 1 and 0", ends, errs)
		}
	})
}

// TestCancelOrderedOnContextEnd is the ordered-index read, which needs a table built with an
// ordered index and so a server of its own.
func TestCancelOrderedOnContextEnd(t *testing.T) {
	d, err := db.OpenConfig(db.Config{Ordered: []db.OrderSpec{{
		Partition: "Owner",
		Keys:      []db.SortKey{{Expr: "JobPrio", Desc: true}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	tx := d.Begin()
	for i := range 2000 {
		ad := classad.New()
		ad.InsertAttrString("Owner", "alice")
		ad.InsertAttr("JobPrio", int64(i))
		tx.NewClassAd(fmt.Sprintf("%d", i), ad)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	f := serveCancelServer(t, NewServer(d), func() { d.Close() }, nil, 1)
	stopOnFirstRow(t, f, func(ctx context.Context) error {
		_, err := f.c.OrderedTable(ctx, DefaultTable, 0, "alice")
		return err
	})
}

// TestTopKRowsMalformedFrameCancels: a top-K reply this build cannot place is refused, and the
// stream behind it is cancelled rather than drained to its end. A scripted server sends each
// malformed frame, then expects the cancel.
func TestTopKRowsMalformedFrameCancels(t *testing.T) {
	item := func(kind byte, rest ...[]byte) func(uint64) []byte {
		return func(id uint64) []byte {
			b := putU8(putI32(respHead(id, stStream), 1), kind)
			for _, r := range rest {
				b = append(b, r...)
			}
			return b
		}
	}
	cases := map[string]func(uint64) []byte{
		"too many group values": item(topKItemGroup, putI32(nil, maxTopKGroupCols+1)),
		"bad group value":       item(topKItemGroup, putI32(nil, 1), []byte{0xff}),
		"row before any group":  item(topKItemRow, putBytes(nil, []byte("x"))),
		"unknown item":          item(0x7f),
	}
	for name, frame := range cases {
		t.Run(name, func(t *testing.T) {
			cconn, sconn := netPipe()
			c := NewClient(cconn, WithPeerSessionAttrs(ServerSessionAttrs()))
			defer c.Close()
			cancelled := make(chan uint64, 1)
			go func() {
				b, err := sconn.ReadMsg()
				if err != nil {
					return
				}
				id, _ := frameReqID(b)
				_ = sconn.WriteMsg(frame(id))
				_ = sconn.WriteMsg(respHead(id, stStream)) // more of the stream, unread
				for {
					b, err := sconn.ReadMsg()
					if err != nil {
						return
					}
					if o, _ := frameOp(b); o == opCancel {
						r := &reader{b: b[9:]}
						cancelled <- r.u64()
						_ = sconn.WriteMsg(respHead(id, stStreamEnd))
						return
					}
				}
			}()
			_, err := c.TopKRowsPerGroupTable(context.Background(), "t", "true", TopKRowsSpec{
				GroupCols: []GroupCol{{Attr: "A"}}, OrderBy: db.OrderOne("A", false), K: 1, Attrs: []string{"A"},
			})
			if !errors.Is(err, errShort) {
				t.Fatalf("err = %v, want errShort", err)
			}
			select {
			case <-cancelled:
			case <-time.After(10 * time.Second):
				t.Fatal("the refused stream was not cancelled")
			}
			deadline := time.Now().Add(10 * time.Second)
			for {
				c.mu.Lock()
				n := len(c.pending)
				c.mu.Unlock()
				if n == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the stream was never released")
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}

// TestCancelFramesTheServerCannotUse: a cancel whose body is short, and a frame too short to
// carry a header, are dropped without a reply and leave the connection serving.
func TestCancelFramesTheServerCannotUse(t *testing.T) {
	f := serveCancel(t, cancelTable(t, 10), nil, 0)
	shortCancel := req(f.c.nextReq.Add(1), opCancel)
	for _, b := range [][]byte{shortCancel, {1, 2, 3, 4}} {
		if _, _, err := f.c.writeFrame(b); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := f.c.QueryRawProject(context.Background(), "t", "true", []string{"ClusterId"}, 0)
	if err != nil || len(rows) != 10 {
		t.Fatalf("after the frames: %d rows, err %v", len(rows), err)
	}
	id, _ := frameReqID(shortCancel)
	if n := f.server.count(id, stBadReq) + f.server.count(id, stErr) + f.server.count(id, stStreamEnd); n != 0 {
		t.Errorf("the server replied to a short cancel (%d frames)", n)
	}
}

// TestRegisterRefusesADuplicateID: two requests in flight under one id cannot both be
// cancellable, since a cancel could not say which it meant; the first keeps the name.
func TestRegisterRefusesADuplicateID(t *testing.T) {
	sc := &serverConn{s: &Server{}, connState: &connState{reqs: map[uint64]*reqWriter{}}}
	a := &reqWriter{sc: sc, reqID: 5}
	b := &reqWriter{sc: sc, reqID: 5}
	if !sc.register(a) {
		t.Fatal("the first request was not registered")
	}
	if sc.register(b) {
		t.Fatal("a second request under the same id was registered")
	}
	sc.unregister(b) // not the registered one: a no-op
	if got := sc.cancelTarget(&reader{b: putU64(nil, 5)}); got != a {
		t.Fatal("unregistering the duplicate removed the original")
	}
}

// TestCancelWriterEdges covers the cancel's own write: it passes the test write hook like every
// other frame, and a failure to write it closes the connection, as any other lost write does.
func TestCancelWriterEdges(t *testing.T) {
	t.Run("write hook", func(t *testing.T) {
		var hooked atomic.Int32
		h := func(b []byte) {
			if frameStatus(b) == stStreamEnd {
				hooked.Add(1)
			}
		}
		writeHook.Store(&h)
		defer writeHook.Store(nil)
		conn := &scriptConn{refuse: func([]byte) error { return nil }}
		rw := &reqWriter{sc: &serverConn{s: &Server{}, connState: &connState{conn: conn}}, reqID: 7, cancel: func() {}}
		rw.cancelByClient()
		if hooked.Load() != 1 || len(conn.framesOf(7)) != 1 {
			t.Fatalf("hook saw %d terminators, transport carried %v", hooked.Load(), conn.framesOf(7))
		}
	})
	t.Run("write fails", func(t *testing.T) {
		conn := &scriptConn{refuse: func([]byte) error { return errors.New("connection reset by peer") }}
		var cancelled atomic.Bool
		rw := &reqWriter{sc: &serverConn{s: &Server{}, connState: &connState{conn: conn}}, reqID: 7, cancel: func() { cancelled.Store(true) }}
		rw.cancelByClient()
		if !conn.closed {
			t.Fatal("a failed cancel write left the connection open")
		}
		if !cancelled.Load() {
			t.Fatal("the request was not cancelled")
		}
		rw.write(respHead(7, stStream))
		if len(conn.written) != 0 {
			t.Fatal("the request wrote after its cancel")
		}
	})
}

// TestTraceStatusForLostFrames: a request that lost a frame and could not even write the error
// for it reports an error, not the success its (absent) frames would suggest; and a cancelled
// request names itself.
func TestTraceStatusForLostFrames(t *testing.T) {
	if got := TraceCancelled.String(); got != "cancelled" {
		t.Fatalf("TraceCancelled.String() = %q", got)
	}
	calls := 0
	conn := &scriptConn{refuse: func([]byte) error {
		calls++
		if calls == 1 {
			return fmt.Errorf("%w: test", ErrFrameTooLarge)
		}
		return errors.New("connection reset by peer")
	}}
	rw := &reqWriter{sc: &serverConn{s: &Server{}, connState: &connState{conn: conn}}, reqID: 7, cancel: func() {}}
	var traced TraceResult
	rt := &requestTrace{rw: rw, finish: func(r TraceResult) { traced = r }}
	rt.writeFrame(respHead(7, stStream))
	rt.done()
	if traced.Status != TraceError || traced.Frames != 0 {
		t.Fatalf("trace = %v with %d frames; want error with none", traced.Status, traced.Frames)
	}
}
