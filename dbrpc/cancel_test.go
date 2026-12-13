package dbrpc

import (
	"context"
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections"
	"github.com/PelicanPlatform/classad/db"
)

// Client-initiated stream cancellation (opCancel). The production trace these pin: an API
// handler wanted one row of a projection read with limit 20000; the client returned after 1 row
// in 9 ms, while the server ran 98 ms and sent 1,145 rows into the client's drain.

const cancelRows = 20000

// cancelTable is a disk-backed catalog with one table of n small ads.
func cancelTable(t *testing.T, n int) *db.Catalog {
	t.Helper()
	cat, err := db.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, err := cat.CreateTable("t")
	if err != nil {
		t.Fatal(err)
	}
	tx := d.Begin()
	for i := range n {
		ad := classad.New()
		ad.InsertAttr("ClusterId", int64(i))
		ad.InsertAttrString("Owner", fmt.Sprintf("user%03d", i%100))
		tx.NewClassAd(fmt.Sprintf("k%06d", i), ad)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return cat
}

// cancelMeter wraps the server's transport. It counts, per request, the frames the server
// wrote by status, notices each cancel frame the server reads, and reports each request's first
// stream frame on first.
//
// gateAfter, when set, holds the server's writes for a request once that many stream frames of
// it have gone out, until a cancel naming that request has arrived. That turns "the server
// stops soon after a cancel" into a bound that does not depend on how fast this machine is:
// without the gate, a fast server could finish the whole stream in the time the client takes to
// send the cancel, and a slow one would look bounded with no cancel at all.
type cancelMeter struct {
	MsgConn
	gateAfter int
	first     chan uint64 // each request's id, when its first stream frame is written

	mu       sync.Mutex
	byStatus map[uint64]map[int32]int
	bytes    map[uint64]int64
	cancels  int
	opened   map[uint64]chan struct{} // per request: closed when a cancel for it is read, or the gate gives up
}

func newCancelMeter(c MsgConn, gateAfter int) *cancelMeter {
	return &cancelMeter{MsgConn: c, gateAfter: gateAfter, first: make(chan uint64, 1024),
		byStatus: map[uint64]map[int32]int{}, bytes: map[uint64]int64{}, opened: map[uint64]chan struct{}{}}
}

// gate is request id's gate channel. Called under mu.
func (m *cancelMeter) gate(id uint64) chan struct{} {
	g := m.opened[id]
	if g == nil {
		g = make(chan struct{})
		m.opened[id] = g
	}
	return g
}

// open opens request id's gate, once.
func (m *cancelMeter) open(id uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g := m.gate(id)
	select {
	case <-g:
	default:
		close(g)
	}
}

func (m *cancelMeter) ReadMsg() ([]byte, error) {
	b, err := m.MsgConn.ReadMsg()
	if err == nil {
		if o, ok := frameOp(b); ok && o == opCancel && len(b) >= 17 {
			m.mu.Lock()
			m.cancels++
			m.mu.Unlock()
			m.open(binary.LittleEndian.Uint64(b[9:17]))
		}
	}
	return b, err
}

func (m *cancelMeter) WriteMsg(b []byte) error {
	id, _ := frameReqID(b)
	st := frameStatus(b)
	if m.gateAfter > 0 && st == stStream {
		m.mu.Lock()
		held := m.byStatus[id][stStream] >= m.gateAfter
		g := m.gate(id)
		m.mu.Unlock()
		if held {
			select {
			case <-g:
			case <-time.After(5 * time.Second):
				// No cancel is coming. Open the gate for good, so a test that expected one
				// fails on its counts rather than timing out frame by frame.
				m.open(id)
			}
		}
	}
	err := m.MsgConn.WriteMsg(b)
	if err == nil {
		m.mu.Lock()
		if m.byStatus[id] == nil {
			m.byStatus[id] = map[int32]int{}
		}
		m.byStatus[id][st]++
		firstRow := st == stStream && m.byStatus[id][stStream] == 1
		m.bytes[id] += int64(len(b))
		m.mu.Unlock()
		if firstRow {
			select {
			case m.first <- id:
			default:
			}
		}
	}
	return err
}

func (m *cancelMeter) count(id uint64, st int32) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.byStatus[id][st]
}

func (m *cancelMeter) bytesOf(id uint64) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bytes[id]
}

func (m *cancelMeter) cancelsRead() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cancels
}

// clientMeter wraps the client's transport and records the op of every request it writes.
type clientMeter struct {
	MsgConn
	mu     sync.Mutex
	ops    []op
	ids    []uint64
	frames [][]byte // the cancel frames, whole
}

func (m *clientMeter) WriteMsg(b []byte) error {
	if o, ok := frameOp(b); ok {
		id, _ := frameReqID(b)
		m.mu.Lock()
		m.ops = append(m.ops, o)
		m.ids = append(m.ids, id)
		if o == opCancel {
			m.frames = append(m.frames, append([]byte(nil), b...))
		}
		m.mu.Unlock()
	}
	return m.MsgConn.WriteMsg(b)
}

// lastStream is the id of the most recent request the client sent that was not a cancel.
func (m *clientMeter) lastStream() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.ops) - 1; i >= 0; i-- {
		if m.ops[i] != opCancel {
			return m.ids[i]
		}
	}
	return 0
}

func (m *clientMeter) sent(o op) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, x := range m.ops {
		if x == o {
			n++
		}
	}
	return n
}

// cancelFixture serves a catalog to one client over real CEDAR streams on net.Pipe, capturing
// the server's query log and the trace results of traced requests.
type cancelFixture struct {
	c      *Client
	server *cancelMeter
	client *clientMeter

	mu     sync.Mutex
	logs   []QueryLog
	traces []TraceResult
	logged chan struct{} // one send per query logged
	traced chan struct{} // one send per trace delivered
}

func serveCancel(t *testing.T, cat *db.Catalog, attrs map[string]string, gateAfter int) *cancelFixture {
	t.Helper()
	return serveCancelServer(t, NewServerCatalog(cat), func() { cat.Close() }, attrs, gateAfter)
}

func serveCancelServer(t *testing.T, s *Server, closeStore func(), attrs map[string]string, gateAfter int) *cancelFixture {
	t.Helper()
	f := &cancelFixture{logged: make(chan struct{}, 1024), traced: make(chan struct{}, 1024)}
	s.EnableQueryStats(QueryStatsOptions{})
	cconn, sconn := cedarPipe()
	f.server = newCancelMeter(sconn, gateAfter)
	f.client = &clientMeter{MsgConn: cconn}
	opts := ServeOptions{
		IncludePrivate: true,
		QueryLog: func(q QueryLog) {
			f.mu.Lock()
			f.logs = append(f.logs, q)
			f.mu.Unlock()
			f.logged <- struct{}{}
		},
		TraceRequest: func(context.Context, TracedRequest) func(TraceResult) {
			return func(r TraceResult) {
				f.mu.Lock()
				f.traces = append(f.traces, r)
				f.mu.Unlock()
				f.traced <- struct{}{}
			}
		},
	}
	go func() { _ = s.ServeConnOpts(f.server, opts) }()
	if attrs == nil {
		attrs = s.SessionAttrs()
	}
	f.c = NewClient(f.client, WithPeerSessionAttrs(attrs),
		WithTraceContext(func(context.Context) (TraceContext, bool) { return sampledTrace(), true }))
	t.Cleanup(func() { f.c.Close(); s.Close(); closeStore() })
	return f
}

// waitLogged waits for the next query to be logged, which happens when its handler returns.
func (f *cancelFixture) waitLogged(t *testing.T) QueryLog {
	t.Helper()
	select {
	case <-f.logged:
	case <-time.After(30 * time.Second):
		t.Fatal("the cancelled request's handler never returned")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logs[len(f.logs)-1]
}

// waitReleased waits until the client has no request pending: every stream's terminator has
// arrived.
func (f *cancelFixture) waitReleased(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		f.c.mu.Lock()
		n := len(f.c.pending)
		f.c.mu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d requests still pending: a cancelled stream never got its terminator", n)
		}
		time.Sleep(time.Millisecond)
	}
}

// firstOnly is a yield that keeps one row and stops.
func firstOnly(got *int) func(string) bool {
	return func(string) bool { *got++; return false }
}

// TestCancelStopsTheServer is the production case: one row wanted from a 20,000-row projection.
// The server must stop scanning and sending soon after the cancel, end the stream with exactly
// one terminator and no error, and record the request as cancelled; the client must return at
// once and the connection must carry the next request.
func TestCancelStopsTheServer(t *testing.T) {
	f := serveCancel(t, cancelTable(t, cancelRows), nil, 1)
	ctx := context.Background()

	got := 0
	start := time.Now()
	err := f.c.QueryRawProjectRefsStream(ctx, "t", "ClusterId >= 0", []string{"ClusterId"}, cancelRows, firstOnly(&got))
	took := time.Since(start)
	if err != nil || got != 1 {
		t.Fatalf("got %d rows, err %v; want the one row and no error", got, err)
	}
	if took > 2*time.Second {
		t.Errorf("the call took %v to return after its consumer stopped", took)
	}
	id := f.client.lastStream()
	q := f.waitLogged(t)
	f.waitReleased(t)

	// How far the server got. Rows counts what the handler produced, written or dropped; the
	// gate holds the second row until the cancel is read, so what follows it is the time the
	// cancel took to take effect and the handler to notice.
	const bound = cancelRows / 10
	rows, frames, ends, errs := q.Rows, f.server.count(id, stStream), f.server.count(id, stStreamEnd), f.server.count(id, stErr)
	sent := f.server.bytesOf(id)
	t.Logf("handler produced %d rows, visited %d records; %d row frames written (%d bytes)",
		rows, q.Scan.RecordsVisited, frames, sent)
	if rows >= bound {
		t.Errorf("the handler produced %d of %d rows after a cancel; want under %d", rows, cancelRows, bound)
	}
	if frames >= bound || frames > rows {
		t.Errorf("the server wrote %d row frames; want under %d and no more than the %d produced", frames, bound, rows)
	}
	if q.Scan.RecordsVisited >= bound {
		t.Errorf("the scan visited %d of %d records after a cancel", q.Scan.RecordsVisited, cancelRows)
	}
	if ends != 1 || errs != 0 {
		t.Errorf("the cancelled stream ended with %d terminators and %d error frames; want 1 and 0", ends, errs)
	}
	if n := f.server.cancelsRead(); n != 1 {
		t.Errorf("the server read %d cancels, want 1", n)
	}

	select {
	case <-f.traced:
	case <-time.After(10 * time.Second):
		t.Fatal("no trace result for the cancelled request")
	}
	f.mu.Lock()
	tr := f.traces[len(f.traces)-1]
	f.mu.Unlock()
	if tr.Status != TraceCancelled {
		t.Errorf("the trace says %v, want cancelled", tr.Status)
	}
	endBytes := int64(len(respHead(id, stStreamEnd))) + 4 // the terminator carries its frame count
	if tr.Frames != frames || tr.Bytes != sent-endBytes {
		t.Errorf("the trace counts %d frames / %d bytes; the transport carried %d row frames / %d bytes before the end",
			tr.Frames, tr.Bytes, frames, sent-endBytes)
	}
	// The phase timings ride the same trace: the cancelled handler still reports its query, and
	// the write phase is the time spent in the writer, dropped frames included, as WriteBlocked is.
	if !tr.HasQuery || tr.Query.Phases.Start.IsZero() || tr.Query.Phases.Accounted() <= 0 {
		t.Errorf("the cancelled request's trace carries no phases: %+v", tr.Query.Phases)
	}
	if w := tr.Query.Phases.Dur[collections.PhaseWrite]; w <= 0 || w != tr.WriteBlocked {
		t.Errorf("write phase %v, WriteBlocked %v; want the same, nonzero", w, tr.WriteBlocked)
	}
	if tr.Frames+tr.Dropped != rows {
		t.Errorf("trace: %d frames written + %d dropped != %d rows produced", tr.Frames, tr.Dropped, rows)
	}

	// The connection carries on. One row, so the gate (which holds a stream's second row until
	// it is cancelled) does not hold it.
	all, err := f.c.QueryRawProject(ctx, "t", "ClusterId == 5", []string{"ClusterId"}, 0)
	if err != nil || len(all) != 1 {
		t.Fatalf("the next request got %d rows, err %v; want 1", len(all), err)
	}
}

// TestCancelEveryStreamOp stops each kind of stream after its first item: the stream must end
// with one terminator and no error, the client must release it, and the handler must stop well
// short of the whole table.
func TestCancelEveryStreamOp(t *testing.T) {
	f := serveCancel(t, cancelTable(t, cancelRows), nil, 1)
	ctx := context.Background()
	ops := []struct {
		name string
		run  func() error
	}{
		{"Query", func() error {
			return f.c.QueryTableStream(ctx, "t", "true", 0, func(string) bool { return false })
		}},
		{"QueryKeys", func() error {
			return f.c.QueryKeysTableStream(ctx, "t", "true", func(string) bool { return false })
		}},
		{"QueryRawProject", func() error {
			return f.c.QueryRawProjectStream(ctx, "t", "true", []string{"ClusterId"}, 0, func(string) bool { return false })
		}},
		{"QueryRawWire", func() error {
			return f.c.QueryRawWireStream(ctx, "t", "true", []string{"ClusterId", "Owner"}, 0, false, func([]byte) bool { return false })
		}},
		{"QueryValues", func() error {
			return f.c.QueryValuesStream(ctx, "t", "true", []string{"ClusterId", "Owner"}, 0, false, func(*ValueBatch) bool { return false })
		}},
	}
	for _, o := range ops {
		t.Run(o.name, func(t *testing.T) {
			if err := o.run(); err != nil {
				t.Fatal(err)
			}
			id := f.client.lastStream()
			q := f.waitLogged(t)
			f.waitReleased(t)
			if ends, errs := f.server.count(id, stStreamEnd), f.server.count(id, stErr); ends != 1 || errs != 0 {
				t.Errorf("ended with %d terminators and %d error frames; want 1 and 0", ends, errs)
			}
			t.Logf("handler produced %d rows in %d frames", q.Rows, f.server.count(id, stStream))
			if q.Rows >= cancelRows/2 {
				t.Errorf("the handler produced %d of %d rows after a cancel", q.Rows, cancelRows)
			}
		})
	}
}

// TestCancelOnContextEnd: a consumer whose own context ends cancels the stream too.
func TestCancelOnContextEnd(t *testing.T) {
	f := serveCancel(t, cancelTable(t, cancelRows), nil, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := f.c.QueryRawProjectStream(ctx, "t", "true", []string{"ClusterId"}, 0, func(string) bool {
		cancel()
		return true
	})
	if err != context.Canceled {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	q := f.waitLogged(t)
	f.waitReleased(t)
	if n := f.client.sent(opCancel); n != 1 {
		t.Fatalf("the client sent %d cancels, want 1", n)
	}
	if q.Rows >= cancelRows/2 {
		t.Errorf("the handler produced %d of %d rows after the caller's context ended", q.Rows, cancelRows)
	}
}

// TestCancelLeavesOtherStreamsWhole runs cancelled and complete streams side by side on one
// connection: every complete one gets every row, and every cancelled one ends once, cleanly.
func TestCancelLeavesOtherStreamsWhole(t *testing.T) {
	const n = 5000
	f := serveCancel(t, cancelTable(t, n), nil, 0)
	ctx := context.Background()
	var wg sync.WaitGroup
	errc := make(chan error, 64)
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				got := 0
				if err := f.c.QueryRawProjectStream(ctx, "t", "true", []string{"ClusterId"}, 0, firstOnly(&got)); err != nil || got != 1 {
					errc <- fmt.Errorf("cancelled stream: %d rows, err %v", got, err)
				}
				return
			}
			got := 0
			if err := f.c.QueryRawProjectStream(ctx, "t", "true", []string{"ClusterId"}, 0, func(string) bool { got++; return true }); err != nil || got != n {
				errc <- fmt.Errorf("complete stream: %d of %d rows, err %v", got, n, err)
			}
		}()
	}
	wg.Wait()
	close(errc)
	for err := range errc {
		t.Error(err)
	}
	// Each handler logs once its last frame has been counted -- or, cancelled, once its context
	// is, which the cancel does only after writing the terminator. The client releasing a stream
	// is not enough: it reads the terminator before the server's write of it returns.
	for range 16 {
		f.waitLogged(t)
	}
	f.waitReleased(t)
	f.server.mu.Lock()
	defer f.server.mu.Unlock()
	for id, by := range f.server.byStatus {
		if by[stStreamEnd] != 1 || by[stErr] != 0 {
			t.Errorf("request %d ended with %d terminators and %d error frames", id, by[stStreamEnd], by[stErr])
		}
	}
}

// TestNoCancelToAnOlderServer: a server that does not advertise the feature is never sent a
// cancel, and the stream is drained to its end as before.
func TestNoCancelToAnOlderServer(t *testing.T) {
	const n = 2000
	f := serveCancel(t, cancelTable(t, n), featuresWithout(FeatStreamCancel), 0)
	if f.c.SupportsNewer(FeatStreamCancel) {
		t.Fatal("SupportsNewer(FeatStreamCancel) is true for a peer that does not name it")
	}
	if (&Client{}).SupportsNewer(FeatStreamCancel) {
		t.Fatal("SupportsNewer(FeatStreamCancel) is true for a peer that advertises nothing")
	}
	got := 0
	if err := f.c.QueryRawProjectStream(context.Background(), "t", "true", []string{"ClusterId"}, 0, firstOnly(&got)); err != nil {
		t.Fatal(err)
	}
	id := f.client.lastStream()
	f.waitLogged(t)
	f.waitReleased(t)
	if c := f.client.sent(opCancel); c != 0 {
		t.Fatalf("the client sent %d cancels to a server without the feature", c)
	}
	if rows := f.server.count(id, stStream); rows != n {
		t.Fatalf("the server sent %d of %d rows; without a cancel it runs to the end", rows, n)
	}
}

// TestCancelUnknownRequestIsIgnored: a cancel for an id never sent, or for a stream that has
// ended, gets no reply and changes nothing.
func TestCancelUnknownRequestIsIgnored(t *testing.T) {
	f := serveCancel(t, cancelTable(t, 10), nil, 0)
	ctx := context.Background()
	rows, err := f.c.QueryRawProject(ctx, "t", "true", []string{"ClusterId"}, 0)
	if err != nil || len(rows) != 10 {
		t.Fatalf("got %d rows, err %v", len(rows), err)
	}
	done := f.client.lastStream()
	f.waitLogged(t)
	cancelID := f.c.nextReq.Add(1)
	if _, _, err := f.c.writeFrame(putU64(req(cancelID, opCancel), done)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.c.writeFrame(putU64(req(f.c.nextReq.Add(1), opCancel), 1<<40)); err != nil {
		t.Fatal(err)
	}
	// A request behind the cancels is answered, so they have been read.
	if rows, err := f.c.QueryRawProject(ctx, "t", "true", []string{"ClusterId"}, 0); err != nil || len(rows) != 10 {
		t.Fatalf("after the cancels: %d rows, err %v", len(rows), err)
	}
	if ends := f.server.count(done, stStreamEnd); ends != 1 {
		t.Errorf("a cancel after the end made %d terminators", ends)
	}
	f.server.mu.Lock()
	defer f.server.mu.Unlock()
	if by := f.server.byStatus[cancelID]; len(by) != 0 {
		t.Errorf("the server replied to a cancel: %v", by)
	}
}

// TestCancelRacingTheEnd races a cancel against a handler finishing its stream, at the writer
// where the decision is made: whichever wins, the request writes exactly one terminator and it
// is the last frame.
func TestCancelRacingTheEnd(t *testing.T) {
	var cancelWon, endWon int
	for i := range 2000 {
		conn := &scriptConn{refuse: func([]byte) error { return nil }}
		sc := &serverConn{s: &Server{}, connState: &connState{conn: conn}}
		var cancelled atomic.Bool
		rw := &reqWriter{sc: sc, reqID: 7, cancel: func() { cancelled.Store(true) }}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range i % 4 {
				rw.write(respHead(7, stStream))
			}
			rw.write(respHead(7, stStreamEnd))
		}()
		go func() {
			defer wg.Done()
			rw.cancelByClient()
		}()
		wg.Wait()
		got := conn.framesOf(7)
		ends := 0
		for _, st := range got {
			if st == stStreamEnd {
				ends++
			}
		}
		if ends != 1 || got[len(got)-1] != stStreamEnd {
			t.Fatalf("iteration %d wrote %v: want exactly one terminator, last", i, got)
		}
		if rw.cancelled {
			cancelWon++
			if !cancelled.Load() {
				t.Fatalf("iteration %d: the cancel took effect without cancelling the request", i)
			}
		} else {
			endWon++
		}
	}
	t.Logf("cancel took effect %d times, the handler's end won %d times", cancelWon, endWon)
}

// TestCancelRacingTheEndOverTheWire races real cancels against short streams that are already
// finishing: every stream ends exactly once and the client releases each.
func TestCancelRacingTheEndOverTheWire(t *testing.T) {
	f := serveCancel(t, cancelTable(t, 3), nil, 0)
	ctx := context.Background()
	const iters = 300
	for range iters {
		got := 0
		if err := f.c.QueryRawProjectStream(ctx, "t", "true", []string{"ClusterId"}, 0, firstOnly(&got)); err != nil {
			t.Fatal(err)
		}
	}
	for range iters {
		f.waitLogged(t)
	}
	f.waitReleased(t)
	f.server.mu.Lock()
	defer f.server.mu.Unlock()
	if len(f.server.byStatus) != iters {
		t.Fatalf("the server answered %d streams, want %d", len(f.server.byStatus), iters)
	}
	for id, by := range f.server.byStatus {
		if by[stStreamEnd] != 1 || by[stErr] != 0 {
			t.Errorf("request %d ended with %d terminators and %d error frames", id, by[stStreamEnd], by[stErr])
		}
	}
}
