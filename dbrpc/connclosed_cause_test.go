package dbrpc

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// failingRead is a transport whose read fails with cause once the request
// has been written.
type failingRead struct {
	MsgConn
	written <-chan struct{}
	cause   error
}

func (f failingRead) ReadMsg() ([]byte, error) {
	<-f.written
	return nil, f.cause
}

var errTransportCause = errors.New("transport cause")

// A failed transport's error reaches callers as both ErrConnClosed and the
// cause itself, so a caller can act on a specific cause (a cedar session the
// server rejected, say) with errors.Is.
func TestConnClosedWrapsCause(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = b.Close() }()
	written := make(chan struct{})
	go func() {
		buf := make([]byte, 1)
		if _, err := b.Read(buf); err == nil {
			close(written)
		}
		_, _ = io.Copy(io.Discard, b)
	}()
	c := NewClient(failingRead{MsgConn: NewStreamConn(a), written: written, cause: errTransportCause})
	defer func() { _ = c.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := c.Tables(ctx)
	if !errors.Is(err, ErrConnClosed) {
		t.Fatalf("Tables: %v, want ErrConnClosed", err)
	}
	if !errors.Is(err, errTransportCause) {
		t.Fatalf("Tables: %v, want the transport's cause reachable with errors.Is", err)
	}
}
