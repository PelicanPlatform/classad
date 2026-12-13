package dbrpc

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/htcondor/cedar/stream"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/db"
)

// Frames that outgrow the transport, and what the server does about them.
//
// The production loss these pin: QueryValues packed 2,048 rows per frame with no byte bound, a
// 29-attribute read built frames over CEDAR's 1 MiB message limit, CEDAR refused them, the
// server discarded the write error, and the stream ended cleanly -- 64,316 of 76,604 rows, six
// whole batches short, and no error anywhere.

// cedarPipe connects a client and a server over REAL CEDAR streams on an in-memory pipe, so the
// transport enforces the real 1 MiB message limit and cedarConn's refusal is the one exercised.
func cedarPipe() (client, server MsgConn) {
	a, b := net.Pipe()
	ctx := context.Background()
	return NewCedarConn(ctx, stream.NewStream(a)), NewCedarConn(ctx, stream.NewStream(b))
}

// frameMeter wraps a server transport. It refuses any frame over limit without writing it -- the
// promise ErrFrameTooLarge makes -- and remembers the largest frame it carried. A limit of 0
// leaves the refusing to the transport underneath.
type frameMeter struct {
	MsgConn
	limit   int
	refused atomic.Int64
	largest atomic.Int64
}

func (m *frameMeter) WriteMsg(b []byte) error {
	if m.limit > 0 && len(b) > m.limit {
		m.refused.Add(1)
		return fmt.Errorf("%w: %d bytes over the test transport's %d", ErrFrameTooLarge, len(b), m.limit)
	}
	err := m.MsgConn.WriteMsg(b)
	if errors.Is(err, ErrFrameTooLarge) {
		m.refused.Add(1)
		return err
	}
	for {
		cur := m.largest.Load()
		if int64(len(b)) <= cur || m.largest.CompareAndSwap(cur, int64(len(b))) {
			break
		}
	}
	return err
}

// boundFixture serves a catalog to one client and captures the server's query log.
type boundFixture struct {
	c     *Client
	meter *frameMeter
	mu    sync.Mutex
	logs  []QueryLog
}

func serveBound(t *testing.T, cat *db.Catalog, overCedar bool, limit int) *boundFixture {
	t.Helper()
	f := &boundFixture{}
	s := NewServerCatalog(cat)
	var cconn, sconn MsgConn
	if overCedar {
		cconn, sconn = cedarPipe()
	} else {
		cconn, sconn = netPipe()
	}
	f.meter = &frameMeter{MsgConn: sconn, limit: limit}
	go func() {
		_ = s.ServeConnOpts(f.meter, ServeOptions{IncludePrivate: true, QueryLog: func(q QueryLog) {
			f.mu.Lock()
			f.logs = append(f.logs, q)
			f.mu.Unlock()
		}})
	}()
	f.c = NewClient(cconn, WithPeerSessionAttrs(s.SessionAttrs()))
	t.Cleanup(func() { f.c.Close(); s.Close(); cat.Close() })
	return f
}

// tookColumns reports how many QueryValues reads the column source served and how many the
// record scan did.
func (f *boundFixture) tookColumns() (columns, records int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.logs {
		q := &f.logs[i]
		if q.Op != "QueryValues" {
			continue
		}
		if q.Columns.Rows > 0 {
			columns++
		} else {
			records++
		}
	}
	return columns, records
}

// readValues streams a value read and returns how many rows arrived, how many distinct
// ClusterIds (column 0) they held, the most rows any one batch carried, and the error.
func readValues(c *Client, table string, attrs []string, limit int, dict bool) (rows, distinct, widest int, err error) {
	seen := map[int64]bool{}
	err = c.QueryValuesStreamOpts(context.Background(), table, "true", attrs, limit, false,
		ValueStreamOptions{Dictionary: dict}, func(b *ValueBatch) bool {
			rows += b.Rows
			widest = max(widest, b.Rows)
			for r := 0; r < b.Rows; r++ {
				if id, ok := b.ValueAt(0, r).IntValue(); ok == nil {
					seen[id] = true
				}
			}
			return true
		})
	return rows, len(seen), widest, err
}

// countStar is the server's own COUNT(*) over an archive, the number a read must match.
func countStar(t *testing.T, c *Client, table string) int {
	t.Helper()
	rows, err := c.ArchiveAggregate(context.Background(), table, "true", nil, []AggSpec{{Func: AggCount, Arg: "*"}})
	if err != nil || len(rows) != 1 || len(rows[0].Values) != 1 {
		t.Fatalf("COUNT(*) on %s: %v %v", table, rows, err)
	}
	n, err := strconv.Atoi(rows[0].Values[0])
	if err != nil {
		t.Fatalf("COUNT(*) on %s = %q: %v", table, rows[0].Values[0], err)
	}
	return n
}

// wideArchive builds an archive whose rows are wide enough that 2,048 of them make a value frame
// well over 1 MiB, with the columnar accelerator built so an unlimited read takes the column
// source.
func wideArchive(t *testing.T, n, width, strLen int) (*db.Catalog, []string) {
	t.Helper()
	cat, err := db.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	arch, err := cat.CreateArchiveTable("jobs", db.ArchiveConfig{SegmentSize: 1 << 16})
	if err != nil {
		t.Fatal(err)
	}
	attrs := []string{"ClusterId"}
	for a := range width {
		attrs = append(attrs, fmt.Sprintf("A%02d", a))
	}
	for i := range n {
		ad := classad.New()
		ad.InsertAttr("ClusterId", int64(i))
		for _, name := range attrs[1:] {
			v := fmt.Sprintf("%s-%06d-", name, i)
			ad.InsertAttrString(name, v+strings.Repeat("x", strLen-len(v)))
		}
		if err := arch.Append(ad); err != nil {
			t.Fatal(err)
		}
	}
	if !arch.BuildAndEnableSchemaScan(4000, 8) {
		t.Skip("no sealed segments to accelerate")
	}
	return cat, attrs
}

// TestQueryValuesWideRowsArriveWhole is the regression for the production loss, over real CEDAR
// streams: thirteen attributes of about 64 bytes make a 2,048-row frame of ~1.6 MiB. Every row
// must arrive, by both sources the op reads from, and the count must match COUNT(*). Before the
// byte bound each over-size batch was refused and dropped and the read came back whole batches
// short with no error; with the bound and without the error path it fails loudly instead.
func TestQueryValuesWideRowsArriveWhole(t *testing.T) {
	const n = 5000
	cat, attrs := wideArchive(t, n, 12, 64)
	f := serveBound(t, cat, true, 0)

	want := countStar(t, f.c, "jobs")
	if want != n {
		t.Fatalf("COUNT(*) = %d, want %d", want, n)
	}
	// An unlimited read takes the column source; a limit of exactly the row count runs the same
	// read down the record scan.
	for _, limit := range []int{0, n} {
		rows, distinct, widest, err := readValues(f.c, "jobs", attrs, limit, false)
		if err != nil {
			t.Fatalf("limit %d: read failed after %d of %d rows: %v", limit, rows, want, err)
		}
		if rows != want || distinct != want {
			t.Fatalf("limit %d: %d rows (%d distinct) arrived of COUNT(*) = %d: %d missing, and no error",
				limit, rows, distinct, want, want-rows)
		}
		if widest >= ValueBatchRows {
			t.Errorf("limit %d: a batch carried %d rows; at this width the byte budget should cut well before the %d-row cap",
				limit, widest, ValueBatchRows)
		}
	}
	if columns, records := f.tookColumns(); columns == 0 || records == 0 {
		t.Fatalf("both sources must be exercised: %d column reads, %d record reads", columns, records)
	}
	if got := f.meter.refused.Load(); got != 0 {
		t.Errorf("the transport refused %d frame(s)", got)
	}
	if got := f.meter.largest.Load(); got > maxBatchFrameBytes {
		t.Errorf("largest frame %d bytes, over the %d-byte budget", got, maxBatchFrameBytes)
	}
}

// TestValueRowTooLargeFailsTheRequest: a single row larger than any message the transport carries
// cannot be split, so the read must FAIL -- an error that says why -- rather than come back short
// and clean. And only that read: the connection, and every other request on it, carry on.
func TestValueRowTooLargeFailsTheRequest(t *testing.T) {
	cat, err := db.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tbl, err := cat.CreateTable("jobs")
	if err != nil {
		t.Fatal(err)
	}
	const small = 20
	for i := range small {
		ad := classad.New()
		ad.InsertAttr("ClusterId", int64(i))
		ad.InsertAttrString("Blob", "small")
		if perr := tbl.Put(fmt.Sprintf("%d.0", i), ad); perr != nil {
			t.Fatal(perr)
		}
	}
	big := classad.New()
	big.InsertAttr("ClusterId", int64(small))
	big.InsertAttrString("Blob", strings.Repeat("b", maxCedarMessage+1024))
	if perr := tbl.Put("big.0", big); perr != nil {
		t.Fatal(perr)
	}
	f := serveBound(t, cat, true, 0)
	ctx := context.Background()

	// The failing read and a healthy one at the same time, on the one connection.
	var wg sync.WaitGroup
	var healthyRows int
	var healthyErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		healthyRows, _, _, healthyErr = readValues(f.c, "jobs", []string{"ClusterId"}, 0, false)
	}()
	rows, _, _, err := readValues(f.c, "jobs", []string{"ClusterId", "Blob"}, 0, false)
	wg.Wait()
	if err == nil {
		t.Fatalf("a row too large for any frame came back as a clean read of %d of %d rows", rows, small+1)
	}
	if !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("the read failed, but not as ErrFrameTooLarge: %v", err)
	}
	if healthyErr != nil || healthyRows != small+1 {
		t.Fatalf("the concurrent read on the same connection: %d rows, %v; want %d, nil", healthyRows, healthyErr, small+1)
	}

	// Afterwards the connection still serves: the same narrow read, a text query, an aggregate.
	if rows, _, _, err := readValues(f.c, "jobs", []string{"ClusterId"}, 0, false); err != nil || rows != small+1 {
		t.Fatalf("after the failure: %d rows, %v; want %d, nil", rows, err, small+1)
	}
	if got, err := f.c.AggregateTable(ctx, "jobs", "true", nil, []AggSpec{{Func: AggCount, Arg: "*"}}); err != nil ||
		len(got) != 1 || got[0].Values[0] != strconv.Itoa(small+1) {
		t.Fatalf("COUNT(*) after the failure: %v, %v", got, err)
	}
	if got := f.meter.refused.Load(); got != 1 {
		t.Errorf("the transport refused %d frames, want exactly the one over-size row", got)
	}
}

// TestReplyWriteFailureClosesTheConnection: a reply write that fails for any reason but a size
// refusal may have left the connection dead or its framing broken, so the server closes it and
// the client fails the read -- where it used to discard the error and end the stream cleanly,
// one batch short.
func TestReplyWriteFailureClosesTheConnection(t *testing.T) {
	cat, attrs := wideArchive(t, 400, 1, 16)
	defer func(old int) { ValueBatchRows = old }(ValueBatchRows)
	ValueBatchRows = 50
	s := NewServerCatalog(cat)
	cconn, sconn := netPipe()
	breaker := &breakingConn{MsgConn: sconn, failAt: 3}
	go func() { _ = s.ServeConnOpts(breaker, ServeOptions{IncludePrivate: true}) }()
	c := NewClient(cconn)
	defer func() { c.Close(); s.Close(); cat.Close() }()

	type result struct {
		rows int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		rows, _, _, err := readValues(c, "jobs", attrs, 0, false)
		done <- result{rows, err}
	}()
	var rows int
	var err error
	select {
	case r := <-done:
		rows, err = r.rows, r.err
	case <-time.After(30 * time.Second):
		t.Fatal("the read never ended: the request was failed but nothing told the client")
	}
	if err == nil {
		t.Fatalf("a reply frame was lost on the wire and the read ended cleanly with %d of 400 rows", rows)
	}
	if !errors.Is(err, ErrConnClosed) {
		t.Fatalf("the read failed, but not as a closed connection: %v", err)
	}
}

// breakingConn fails its failAt'th streamed frame with an ordinary I/O error, writing nothing.
type breakingConn struct {
	MsgConn
	failAt int
	n      atomic.Int32
}

func (b *breakingConn) WriteMsg(p []byte) error {
	if frameStatus(p) == stStream && int(b.n.Add(1)) == b.failAt {
		return errors.New("write: broken pipe")
	}
	return b.MsgConn.WriteMsg(p)
}

// TestWatchEventTooLargeEndsTheWatch: a watch that cannot deliver an event must END, so its
// consumer resumes from the last cursor it saw -- before the lost event -- rather than carry on
// past it. It used to drop the event and keep streaming, a silent gap in a mirror.
func TestWatchEventTooLargeEndsTheWatch(t *testing.T) {
	cat, err := db.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tbl, err := cat.CreateTable("jobs")
	if err != nil {
		t.Fatal(err)
	}
	f := serveBound(t, cat, true, 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events, stop, err := f.c.WatchTable(ctx, "jobs", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	put := func(key string, blob int) {
		ad := classad.New()
		ad.InsertAttrString("Blob", strings.Repeat("w", blob))
		if err := tbl.Put(key, ad); err != nil {
			t.Fatal(err)
		}
	}
	put("before", 10)
	put("big", maxCedarMessage+1024)
	put("after", 10)

	var got []string
	timeout := time.After(20 * time.Second)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				for _, k := range got {
					if k == "after" {
						t.Fatalf("the watch delivered %v: an event past the lost one, a gap", got)
					}
				}
				// Ended. The connection still serves.
				if _, err := f.c.AggregateTable(context.Background(), "jobs", "true", nil,
					[]AggSpec{{Func: AggCount, Arg: "*"}}); err != nil {
					t.Fatalf("after the watch ended: %v", err)
				}
				return
			}
			got = append(got, ev.Key)
			if ev.Key == "after" {
				t.Fatalf("the watch delivered %v: the event before %q was lost and the watch carried on", got, ev.Key)
			}
		case <-timeout:
			t.Fatalf("the watch neither ended nor delivered past the lost event; got %v", got)
		}
	}
}

// TestCedarConnRefusesOversizeWithoutWriting: cedarConn turns a message over maxCedarMessage into
// ErrFrameTooLarge before CEDAR sees any of it, and the stream is untouched -- the next message
// arrives intact. The server's choice between failing one request and closing the connection rests on
// exactly this.
func TestCedarConnRefusesOversizeWithoutWriting(t *testing.T) {
	a, b := cedarPipe()
	defer a.Close()
	defer b.Close()
	if err := a.WriteMsg(make([]byte, maxCedarMessage+1)); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("oversize write: %v, want ErrFrameTooLarge", err)
	}
	got := make(chan []byte, 1)
	go func() {
		m, _ := b.ReadMsg()
		got <- m
	}()
	full := make([]byte, maxCedarMessage)
	full[0], full[len(full)-1] = 'a', 'z'
	if err := a.WriteMsg(full); err != nil {
		t.Fatalf("a message at the limit: %v", err)
	}
	select {
	case m := <-got:
		if len(m) != len(full) || m[0] != 'a' || m[len(m)-1] != 'z' {
			t.Fatalf("the frame after a refusal arrived as %d bytes", len(m))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the frame after a refusal never arrived")
	}
}

// TestValueFramesStayUnderTheByteBudget holds the encoder's size accounting to its claim: it is
// an UPPER bound, so no frame it builds can pass the budget. The budget is shrunk to a few KiB and
// the transport refuses anything over it, over cells of every kind -- dense, exceptions, strings
// of every length, dictionary columns -- down both sources.
func TestValueFramesStayUnderTheByteBudget(t *testing.T) {
	defer func(old int) { valueFrameBudget = old }(valueFrameBudget)
	valueFrameBudget = 6 << 10

	const n = 3000
	cat, err := db.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	arch, err := cat.CreateArchiveTable("jobs", db.ArchiveConfig{SegmentSize: 1 << 14})
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		ad := classad.New()
		ad.InsertAttr("ClusterId", int64(i))
		ad.InsertAttrString("Owner", fmt.Sprintf("u%d", i%5)) // dictionary-friendly
		ad.InsertAttrString("Path", strings.Repeat("p", (i*37)%300))
		if i%13 == 0 {
			ad.InsertAttrString("Mem", "lots") // an exception in an int column
		} else {
			ad.InsertAttr("Mem", int64(i*512))
		}
		ad.InsertAttrFloat("Load", float64(i)/7)
		ad.InsertAttrBool("Held", i%3 == 0)
		if err := arch.Append(ad); err != nil {
			t.Fatal(err)
		}
	}
	if !arch.BuildAndEnableSchemaScan(4000, 8) {
		t.Skip("no sealed segments to accelerate")
	}
	f := serveBound(t, cat, false, valueFrameBudget)
	attrs := []string{"ClusterId", "Owner", "Path", "Mem", "Load", "Held", "Absent"}
	for _, dict := range []bool{false, true} {
		for _, limit := range []int{0, n} {
			rows, distinct, widest, err := readValues(f.c, "jobs", attrs, limit, dict)
			if err != nil {
				t.Fatalf("dict=%v limit=%d: failed after %d rows: %v", dict, limit, rows, err)
			}
			if rows != n || distinct != n {
				t.Fatalf("dict=%v limit=%d: %d rows (%d distinct), want %d", dict, limit, rows, distinct, n)
			}
			if widest < 2 {
				t.Fatalf("dict=%v limit=%d: one row per frame; the budget is not being packed", dict, limit)
			}
		}
	}
	if columns, records := f.tookColumns(); columns == 0 || records == 0 {
		t.Fatalf("both sources must be exercised: %d column reads, %d record reads", columns, records)
	}
	if got := f.meter.refused.Load(); got != 0 {
		t.Fatalf("%d frame(s) went past the %d-byte budget", got, valueFrameBudget)
	}
}

// TestWireBatchBudgetHeldUnderTheTransportLimit: WireBatchBudget is a deployment's to raise, and
// raising it past 1 MiB must not build wire-row frames the transport refuses.
func TestWireBatchBudgetHeldUnderTheTransportLimit(t *testing.T) {
	defer func(old int) { WireBatchBudget = old }(WireBatchBudget)
	WireBatchBudget = 16 << 20

	cat, attrs := wideArchive(t, 400, 1, 10<<10)
	f := serveBound(t, cat, true, 0)
	rows := 0
	err := f.c.QueryRawWireStream(context.Background(), "jobs", "true", attrs, 0, false, func([]byte) bool {
		rows++
		return true
	})
	if err != nil {
		t.Fatalf("failed after %d of 400 rows: %v", rows, err)
	}
	if rows != 400 {
		t.Fatalf("%d of 400 rows arrived", rows)
	}
}

// batchedFrames checks frames of [head][count u32][items], as the wire batchers write them:
// each payload is within budget unless the frame carries a single item. It returns the total
// item count.
func batchedFrames(t *testing.T, frames [][]byte, budget int) int {
	t.Helper()
	total := 0
	for i, fr := range frames {
		if frameStatus(fr) != stStream {
			continue
		}
		n := int(binary.LittleEndian.Uint32(fr[12:16]))
		total += n
		if payload := len(fr) - wireFrameHead; payload > budget && n > 1 {
			t.Errorf("frame %d: %d items in %d payload bytes, over the %d budget", i, n, payload, budget)
		}
	}
	return total
}

func captureFrames() (*[][]byte, func([]byte)) {
	var frames [][]byte
	return &frames, func(b []byte) { frames = append(frames, append([]byte(nil), b...)) }
}

// TestJoinAggFramesStayUnderBudget: opJoinAgg measures a row by rendering it, and used to send a
// frame that overshot the budget by the row that crossed it. Now that row moves to the next frame.
func TestJoinAggFramesStayUnderBudget(t *testing.T) {
	rows := make([]db.AggRow, 12)
	for i := range rows {
		rows[i] = db.AggRow{Group: []string{strconv.Itoa(i)}, Values: []string{strings.Repeat("v", 25<<10)}}
	}
	frames, write := captureFrames()
	writeJoinAggRows(1, rows, write)
	if got := batchedFrames(t, *frames, wireBatchBudget()); got != len(rows) {
		t.Fatalf("%d rows in the frames, want %d", got, len(rows))
	}
}

// TestTopKRowsGroupHeadersStayUnderBudget: a top-K group header is rendered, then measured; one
// that would take the frame over the budget starts the next frame instead.
func TestTopKRowsGroupHeadersStayUnderBudget(t *testing.T) {
	groups := make([]db.TopKRowsWireGroup, 8)
	for i := range groups {
		groups[i] = db.TopKRowsWireGroup{
			Values: []classad.Value{classad.NewStringValue(strings.Repeat("g", 20<<10) + strconv.Itoa(i))},
			Rows:   [][]byte{[]byte("r")},
		}
	}
	frames, write := captureFrames()
	writeTopKRows(1, groups, write, nil)
	if got := batchedFrames(t, *frames, wireBatchBudget()); got != 2*len(groups) {
		t.Fatalf("%d items in the frames, want %d", got, 2*len(groups))
	}
}

// TestSnapshotChunksAreBounded: one large Write from the snapshot used to become one frame as large
// as the Write. It is cut into chunks now, and they reassemble to the same bytes.
func TestSnapshotChunksAreBounded(t *testing.T) {
	frames, write := captureFrames()
	w := &chunkWriter{ctx: context.Background(), write: write, reqID: 1}
	in := make([]byte, 5*snapChunk+123)
	for i := range in {
		in[i] = byte(i)
	}
	if n, err := w.Write(in[:10]); err != nil || n != 10 {
		t.Fatal(n, err)
	}
	if n, err := w.Write(in[10:]); err != nil || n != len(in)-10 {
		t.Fatal(n, err)
	}
	w.flush()
	var out []byte
	for i, fr := range *frames {
		_, _, body, ok := respHeader(fr)
		if !ok {
			t.Fatalf("frame %d unparseable", i)
		}
		chunk := body.bytesRef()
		if len(chunk) > snapChunk {
			t.Errorf("frame %d carries %d bytes, over the %d chunk", i, len(chunk), snapChunk)
		}
		out = append(out, chunk...)
	}
	if !bytes.Equal(out, in) {
		t.Fatalf("the chunks reassemble to %d bytes, not the %d written", len(out), len(in))
	}
}

// scriptConn is a transport whose writes a test decides: refuse returns the error for a frame,
// or nil to write it.
type scriptConn struct {
	refuse  func([]byte) error
	written [][]byte
	closed  bool
}

func (c *scriptConn) WriteMsg(b []byte) error {
	if err := c.refuse(b); err != nil {
		return err
	}
	c.written = append(c.written, append([]byte(nil), b...))
	return nil
}
func (c *scriptConn) ReadMsg() ([]byte, error) { select {} }
func (c *scriptConn) Close() error             { c.closed = true; return nil }

// framesOf lists the status of each written frame belonging to reqID.
func (c *scriptConn) framesOf(reqID uint64) []int32 {
	var out []int32
	for _, b := range c.written {
		if id, _ := frameReqID(b); id == reqID {
			out = append(out, frameStatus(b))
		}
	}
	return out
}

// TestReplyWriterFailsTheRequestOnce pins the writer's contract directly, since a handler that
// checks its context hides most of it: a refused frame produces one error and one terminator for
// its request, cancels the request, and drops everything the request writes afterwards -- its
// own terminator, or a contained panic's second error -- while other requests are untouched. Any
// other write failure closes the connection.
func TestReplyWriterFailsTheRequestOnce(t *testing.T) {
	big := func(id uint64) []byte { return append(respHead(id, stStream), make([]byte, 2000)...) }

	t.Run("size refusal", func(t *testing.T) {
		conn := &scriptConn{refuse: func(b []byte) error {
			if len(b) > 1000 {
				return fmt.Errorf("%w: test", ErrFrameTooLarge)
			}
			return nil
		}}
		sc := &serverConn{s: &Server{}, connState: &connState{conn: conn}}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		rw := &reqWriter{sc: sc, reqID: 7, cancel: cancel}
		var traced TraceResult
		rt := &requestTrace{rw: rw, finish: func(r TraceResult) { traced = r }}
		other := &reqWriter{sc: sc, reqID: 8, cancel: func() {}}

		rt.writeFrame(respHead(7, stStream))
		rt.writeFrame(big(7))
		other.write(respHead(8, stStream))
		rt.writeFrame(respHead(7, stStream))
		rw.write(respErr(7, "a contained panic's error")) // past the trace; the writer still counts it
		rt.writeFrame(respHead(7, stStreamEnd))
		other.write(respHead(8, stStreamEnd))
		rt.done()

		if got, want := fmt.Sprint(conn.framesOf(7)), fmt.Sprint([]int32{stStream, stErr, stStreamEnd}); got != want {
			t.Fatalf("request 7 wrote %s, want %s: one batch, then exactly one error and one end", got, want)
		}
		if got, want := fmt.Sprint(conn.framesOf(8)), fmt.Sprint([]int32{stStream, stStreamEnd}); got != want {
			t.Fatalf("the other request wrote %s, want %s", got, want)
		}
		_, _, body, _ := respHeader(conn.written[1])
		if err := statusErr(stErr, body); !errors.Is(err, ErrFrameTooLarge) {
			t.Fatalf("the error frame reads as %v, not ErrFrameTooLarge", err)
		}
		if ctx.Err() == nil {
			t.Fatal("the failed request's context was not cancelled")
		}
		if conn.closed {
			t.Fatal("a size refusal closed the connection")
		}
		if traced.Status != TraceError {
			t.Fatalf("the trace reports %v for a request that lost a frame", traced.Status)
		}
	})

	t.Run("outside a request", func(t *testing.T) {
		conn := &scriptConn{refuse: func(b []byte) error {
			if len(b) > 1000 {
				return fmt.Errorf("%w: test", ErrFrameTooLarge)
			}
			return nil
		}}
		sc := &serverConn{s: &Server{}, connState: &connState{conn: conn}}
		sc.send(big(9), nil)
		if got, want := fmt.Sprint(conn.framesOf(9)), fmt.Sprint([]int32{stErr, stStreamEnd}); got != want {
			t.Fatalf("wrote %s, want %s", got, want)
		}
	})

	t.Run("other failure", func(t *testing.T) {
		fail := true
		conn := &scriptConn{refuse: func([]byte) error {
			if fail {
				fail = false
				return errors.New("connection reset by peer")
			}
			return nil
		}}
		sc := &serverConn{s: &Server{}, connState: &connState{conn: conn}}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		rw := &reqWriter{sc: sc, reqID: 7, cancel: cancel}
		rw.write(respHead(7, stStream))
		rw.write(respHead(7, stStreamEnd))
		if !conn.closed {
			t.Fatal("a failed write left the connection open")
		}
		if got := conn.framesOf(7); len(got) != 0 {
			t.Fatalf("the request wrote %v after its frame was lost", got)
		}
		if ctx.Err() == nil {
			t.Fatal("the failed request's context was not cancelled")
		}
	})
}
