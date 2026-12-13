package dbrpc

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"sync"
	"testing"
	"time"
)

// A server that refuses a stream -- by dropping the connection as soon as it reads the request,
// as a server shutting down or a transport refusing the peer does -- must surface as an error
// at every stream API, never as an empty result. These tests drive the client against a
// scripted peer so the refusal lands at a chosen point.

// refusalConn is a client-side MsgConn whose peer is a script: every request the client writes
// is handed to onRequest, which returns the frames to answer with and whether to drop the
// connection after them.
type refusalConn struct {
	in        chan []byte
	closed    chan struct{}
	closeOnce sync.Once
	onRequest func(req []byte) (replies [][]byte, drop bool)
	// waitDropped, when set, makes WriteMsg wait for the client to have recorded the dropped
	// connection before it returns: the refusal then lands before the caller's next step,
	// which is the window that lost it.
	waitDropped func()
}

func newRefusalConn(on func(req []byte) ([][]byte, bool)) *refusalConn {
	return &refusalConn{in: make(chan []byte, 1024), closed: make(chan struct{}), onRequest: on}
}

func (s *refusalConn) WriteMsg(b []byte) error {
	select {
	case <-s.closed:
		return io.ErrClosedPipe
	default:
	}
	replies, drop := s.onRequest(append([]byte(nil), b...))
	for _, r := range replies {
		s.in <- r
	}
	if drop {
		s.drop()
		if s.waitDropped != nil {
			s.waitDropped()
		}
	}
	return nil
}

func (s *refusalConn) drop() { s.closeOnce.Do(func() { close(s.closed) }) }

func (s *refusalConn) ReadMsg() ([]byte, error) {
	select {
	case b := <-s.in:
		return b, nil
	case <-s.closed:
		// Frames queued before the drop are still delivered, as a socket's buffer would be.
		select {
		case b := <-s.in:
			return b, nil
		default:
		}
		return nil, io.EOF
	}
}

func (s *refusalConn) Close() error { s.drop(); return nil }

// reqIDOf reads the request id from a client request frame.
func reqIDOf(t *testing.T, req []byte) uint64 {
	t.Helper()
	id, ok := frameReqID(req)
	if !ok {
		t.Fatalf("unparseable request frame")
	}
	return id
}

// waitClosed blocks until the client has recorded its connection's failure.
func waitClosed(c *Client) func() {
	return func() {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			c.mu.Lock()
			done := c.closeErr != nil
			c.mu.Unlock()
			if done {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}
}

// streamAPIs is one call per streaming reader family, each collecting what it got.
func streamAPIs() map[string]func(ctx context.Context, c *Client) (int, error) {
	return map[string]func(ctx context.Context, c *Client) (int, error){
		"QueryRawWireRefsStream": func(ctx context.Context, c *Client) (int, error) {
			n := 0
			err := c.QueryRawWireRefsStream(ctx, "history", "true", []string{"Owner"}, 0, false, func([]byte) bool { n++; return true })
			return n, err
		},
		"QueryRawWireStream": func(ctx context.Context, c *Client) (int, error) {
			n := 0
			err := c.QueryRawWireStream(ctx, "history", "true", []string{"Owner"}, 0, false, func([]byte) bool { n++; return true })
			return n, err
		},
		"QueryValues": func(ctx context.Context, c *Client) (int, error) {
			b, err := c.QueryValues(ctx, "history", "true", []string{"Owner"}, 0, false)
			return len(b), err
		},
		"QueryRawProjectStream": func(ctx context.Context, c *Client) (int, error) {
			n := 0
			err := c.QueryRawProjectStream(ctx, "history", "true", []string{"Owner"}, 0, func(string) bool { n++; return true })
			return n, err
		},
		"QueryRawProjectRefsStream": func(ctx context.Context, c *Client) (int, error) {
			n := 0
			err := c.QueryRawProjectRefsStream(ctx, "history", "true", []string{"Owner"}, 0, func(string) bool { n++; return true })
			return n, err
		},
		"QueryTable": func(ctx context.Context, c *Client) (int, error) {
			out, err := c.QueryTable(ctx, "history", "true", 0)
			return len(out), err
		},
	}
}

// The refusal lands before the stream's caller has looked up its pending entry. The entry is
// already gone (failAll reaped it), so the reader found nothing, took the closed channel for
// the stream's terminator and returned 0 rows and nil.
func TestStreamRefusedBeforeAnyFrameIsAnError(t *testing.T) {
	for name, call := range streamAPIs() {
		t.Run(name, func(t *testing.T) {
			sc := newRefusalConn(func([]byte) ([][]byte, bool) { return nil, true })
			c := NewClient(sc)
			defer c.Close()
			sc.waitDropped = waitClosed(c)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			n, err := call(ctx, c)
			if err == nil {
				t.Fatalf("the server dropped the connection on the request; got %d rows and no error", n)
			}
			if !errors.Is(err, ErrConnClosed) {
				t.Fatalf("error = %v, want one wrapping ErrConnClosed", err)
			}
		})
	}
}

// The same refusal without the forced ordering: whichever way the race falls, the answer is an
// error.
func TestStreamRefusedRacyIsAnError(t *testing.T) {
	for name, call := range streamAPIs() {
		t.Run(name, func(t *testing.T) {
			for i := 0; i < 200; i++ {
				sc := newRefusalConn(func([]byte) ([][]byte, bool) { return nil, true })
				c := NewClient(sc)
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				n, err := call(ctx, c)
				cancel()
				c.Close()
				if err == nil {
					t.Fatalf("iteration %d: dropped connection read as %d rows and no error", i, n)
				}
			}
		})
	}
}

// A server that sends some rows and then drops the connection, with no terminator: short, and
// must say so.
func TestWireStreamDroppedAfterRowsIsAnError(t *testing.T) {
	sc := newRefusalConn(func(req []byte) ([][]byte, bool) {
		id := reqIDOf(t, req)
		return [][]byte{wireRowsFrame(id, 3)}, true
	})
	c := NewClient(sc)
	defer c.Close()
	sc.waitDropped = waitClosed(c)
	n := 0
	err := c.QueryRawWireRefsStream(context.Background(), "history", "true", nil, 0, false, func([]byte) bool { n++; return true })
	if err == nil || !errors.Is(err, ErrConnClosed) {
		t.Fatalf("stream cut after %d rows returned err=%v, want ErrConnClosed", n, err)
	}
}

// wireRowsFrame is one stStream frame of a plain (no name table) wire-row stream carrying n
// empty rows.
func wireRowsFrame(id uint64, n int) []byte {
	b := putI32(respHead(id, stStream), int32(n))
	for i := 0; i < n; i++ {
		b = putBytes(b, []byte{})
	}
	return b
}

// countedEnd is a stream terminator carrying a frame count, as a counting server writes it.
func countedEnd(id uint64, frames uint32) []byte {
	return binary.LittleEndian.AppendUint32(respHead(id, stStreamEnd), frames)
}

// A stream that ends with its terminator but lost a frame on the way is short and says it is
// complete; the terminator's count is what tells the two apart.
func TestStreamTerminatorCountIsChecked(t *testing.T) {
	cases := []struct {
		name    string
		replies func(id uint64) [][]byte
		wantErr bool
	}{
		{"counted, all arrived", func(id uint64) [][]byte {
			return [][]byte{wireRowsFrame(id, 2), wireRowsFrame(id, 2), countedEnd(id, 2)}
		}, false},
		{"counted, one lost", func(id uint64) [][]byte {
			return [][]byte{wireRowsFrame(id, 2), countedEnd(id, 2)}
		}, true},
		{"uncounted (older server)", func(id uint64) [][]byte {
			return [][]byte{wireRowsFrame(id, 2), respHead(id, stStreamEnd)}
		}, false},
		{"counted, empty answer", func(id uint64) [][]byte {
			return [][]byte{countedEnd(id, 0)}
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rc := newRefusalConn(func(req []byte) ([][]byte, bool) {
				return tc.replies(reqIDOf(t, req)), false
			})
			c := NewClient(rc)
			defer c.Close()
			n := 0
			err := c.QueryRawWireRefsStream(context.Background(), "history", "true", nil, 0, false, func([]byte) bool { n++; return true })
			if tc.wantErr {
				if !errors.Is(err, ErrStreamIncomplete) {
					t.Fatalf("got %d rows and err=%v; want ErrStreamIncomplete", n, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("complete stream returned %v", err)
			}
		})
	}
}

// finish ends a stream its handler left open. A handler that stopped without reporting
// anything gets an error frame ahead of the terminator; one that reported an error gets only
// the terminator; one that ended its stream gets nothing.
func TestServerFinishEndsAnOpenStream(t *testing.T) {
	newRW := func() (*reqWriter, *scriptConn) {
		conn := &scriptConn{refuse: func([]byte) error { return nil }}
		return &reqWriter{sc: &serverConn{s: &Server{}, connState: &connState{conn: conn}}, reqID: 7, cancel: func() {}, stream: true}, conn
	}
	t.Run("stopped silently", func(t *testing.T) {
		rw, conn := newRW()
		rw.write(wireRowsFrame(7, 3))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		rw.finish(ctx)
		got := conn.framesOf(7)
		if len(got) != 3 || got[0] != stStream || got[1] != stErr || got[2] != stStreamEnd {
			t.Fatalf("frames = %v; want stream, error, end", got)
		}
		_, _, body, _ := respHeader(conn.written[1])
		se := &ServerError{Msg: body.str()}
		if !errors.Is(se, ErrStreamIncomplete) {
			t.Fatalf("error frame %q does not map to ErrStreamIncomplete", se.Msg)
		}
		end := conn.written[2]
		if len(end) != respHeadLen+4 || binary.LittleEndian.Uint32(end[respHeadLen:]) != 2 {
			t.Fatalf("terminator %x does not count the 2 frames before it", end)
		}
	})
	t.Run("after an error", func(t *testing.T) {
		rw, conn := newRW()
		rw.write(respErr(7, "no such table: x"))
		rw.finish(context.Background())
		if got := conn.framesOf(7); len(got) != 2 || got[0] != stErr || got[1] != stStreamEnd {
			t.Fatalf("frames = %v; want the handler's error then one end", got)
		}
	})
	t.Run("already ended", func(t *testing.T) {
		rw, conn := newRW()
		rw.write(wireRowsFrame(7, 1))
		rw.write(respHead(7, stStreamEnd))
		rw.finish(context.Background())
		if got := conn.framesOf(7); len(got) != 2 {
			t.Fatalf("frames = %v; finish wrote to a stream that had ended", got)
		}
	})
	t.Run("cancelled by client", func(t *testing.T) {
		rw, conn := newRW()
		rw.cancelByClient()
		rw.finish(context.Background())
		if got := conn.framesOf(7); len(got) != 1 || got[0] != stStreamEnd {
			t.Fatalf("frames = %v; want only the cancel's terminator", got)
		}
	})
}

// A stream request the server refuses with an error frame and no terminator (an unknown
// table) is ended by the server, so the client's stream entry is released rather than kept
// for the life of the connection.
func TestRefusedStreamIsReleased(t *testing.T) {
	c, _, cleanup := truncationPair(t, 1)
	defer cleanup()
	err := c.QueryRawWireRefsStream(context.Background(), "no-such-table", "true", nil, 0, false, func([]byte) bool { return true })
	var se *ServerError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want the server's refusal", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		c.mu.Lock()
		n := len(c.pending)
		c.mu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d requests still pending after a refused stream", n)
		}
		time.Sleep(time.Millisecond)
	}
}
