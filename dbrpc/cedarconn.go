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

// maxCedarFrame is the most plaintext cedarConn puts in one CEDAR frame.
const maxCedarFrame = stream.MaxMessageSize - cedarFrameOverhead

// maxCedarMessage is the largest dbrpc message cedarConn sends or accepts: sixteen frames, the
// bound golang-cedar puts on a message reassembled from frames (stream.MaxTotalMessageSize).
// Batched frames stop at maxBatchFrameBytes, under one frame. Only a single item too large for any
// one frame -- a watch event or a row carrying one ad of several MiB -- is sent across frames.
const maxCedarMessage = 16 * maxCedarFrame

// WriteMsg sends b as one CEDAR message: one frame when it fits, else as many partial frames as
// it takes, the last carrying the end-of-message flag. Every reader since dbrpc's first release
// reassembles a message to that flag (ReadMsg), so no peer needs to be told. Callers serialize
// WriteMsg (the server's outMu, the client's writeMu), so another message's frames cannot land
// between these.
//
// A message over maxCedarMessage is refused HERE, before CEDAR sees any of it, with an error
// wrapping ErrFrameTooLarge: the server must tell that refusal (nothing written, the connection
// fine, fail just this request) from a write that failed on the socket (the connection is gone,
// or its framing is), and CEDAR's own refusal is an unwrapped fmt error whose wording is not an
// API. Checking first makes the promise ErrFrameTooLarge carries -- none of the message went out
// -- true by construction. A socket error partway through a multi-frame message is the second
// kind: the stream is unusable, and the caller closes it.
//
// The per-frame bound assumes encryption's overhead whether or not the stream encrypts, so an
// unencrypted stream leaves unused the last 32 bytes below MaxMessageSize that CEDAR would take.
func (c *cedarConn) WriteMsg(b []byte) error {
	if len(b) > maxCedarMessage {
		return fmt.Errorf("%w: %d bytes, CEDAR carries at most %d", ErrFrameTooLarge, len(b), maxCedarMessage)
	}
	for len(b) > maxCedarFrame {
		if err := c.s.SendPartialMessage(c.ctx, b[:maxCedarFrame]); err != nil {
			return err
		}
		b = b[maxCedarFrame:]
	}
	return c.s.SendMessage(c.ctx, b)
}

// ReadMsg reads one message, reassembling its frames to end-of-message; ReadFrame reuses its
// buffer, so each frame is copied. A message that runs past maxCedarMessage is an error and ends
// the connection: no conforming writer sends one, and without the bound a peer that never sets
// the end flag grows the buffer until the process dies.
func (c *cedarConn) ReadMsg() ([]byte, error) {
	var msg []byte
	for {
		data, eom, err := c.s.ReadFrame(c.ctx)
		if err != nil {
			return nil, err
		}
		if len(msg)+len(data) > maxCedarMessage {
			return nil, fmt.Errorf("dbrpc: a message from the peer ran past %d bytes without ending", maxCedarMessage)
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
