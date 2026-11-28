package dbrpc

import (
	"context"
	"fmt"

	"github.com/htcondor/cedar/stream"
)

// cedarConn adapts a CEDAR stream to MsgConn: each dbrpc message is one CEDAR
// message. Crypto and framing are CEDAR's; dbrpc adds only the request-id mux on top.
type cedarConn struct {
	s   *stream.Stream
	ctx context.Context
}

// NewCedarConn wraps an established CEDAR stream (from a client dial, or a server
// HandlerFunc's Conn.Stream) as a dbrpc transport. ctx bounds the connection's I/O.
func NewCedarConn(ctx context.Context, s *stream.Stream) MsgConn {
	return &cedarConn{s: s, ctx: ctx}
}

// cedarFrameOverhead is the most CEDAR adds to a message on the wire: AES-GCM's 16-byte tag,
// plus a 16-byte IV on the first encrypted frame of a stream. The stream bounds the ON-WIRE
// length by MaxMessageSize, so this is what a plaintext frame has to leave room for.
const cedarFrameOverhead = 32

// maxCedarFrame is the largest dbrpc frame cedarConn hands to CEDAR.
const maxCedarFrame = stream.MaxMessageSize - cedarFrameOverhead

// WriteMsg sends b as one CEDAR message. A frame too large for the stream is refused HERE,
// before CEDAR sees it, with an error wrapping ErrFrameTooLarge: the server must tell that
// refusal (nothing written, the connection fine, fail just this request) from a write that
// failed on the socket (the connection is gone, or its framing is), and CEDAR's own refusal is
// an unwrapped fmt error whose wording is not an API. Checking first makes the promise
// ErrFrameTooLarge carries -- none of the frame went out -- true by construction.
//
// The bound assumes encryption's overhead whether or not the stream encrypts, so an
// unencrypted stream refuses the last 32 bytes below MaxMessageSize that CEDAR would take.
// Nothing dbrpc builds by design comes near it: every batched frame stops at
// maxBatchFrameBytes, 4 KiB under the limit.
func (c *cedarConn) WriteMsg(b []byte) error {
	if len(b) > maxCedarFrame {
		return fmt.Errorf("%w: %d bytes, CEDAR carries at most %d", ErrFrameTooLarge, len(b), maxCedarFrame)
	}
	return c.s.SendMessage(c.ctx, b)
}

func (c *cedarConn) ReadMsg() ([]byte, error) {
	// A dbrpc message is one CEDAR SendMessage, but read defensively across frames to
	// end-of-message; ReadFrame reuses its buffer, so copy each frame.
	var msg []byte
	for {
		data, eom, err := c.s.ReadFrame(c.ctx)
		if err != nil {
			return nil, err
		}
		msg = append(msg, data...)
		if eom {
			return msg, nil
		}
	}
}

func (c *cedarConn) Close() error {
	if conn := c.s.GetConnection(); conn != nil {
		return conn.Close()
	}
	return nil
}
