package dbrpc

import (
	"context"
	"errors"
	"fmt"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/wire"
)

// Wire-form writes: an ad crosses as a self-contained wire record (wire.EncodeInline) rather than
// old-ClassAd text.
//
// Old-ClassAd text is one attribute per line, its strings escaping only the delimiter, so it
// cannot carry every value the store holds: a string holding a newline is split by the parser, or
// refused. The text write ops (opNewAd, opNewAdBatch, opArchiveAppend) inherit that, so a client
// importing history or restoring a backup could not write such a value at all. These ops take the
// store's own record encoding, which carries any value, and are otherwise their text counterparts:
// the same authorization, table gating, system-key refusal and depth check.
//
// A client gates on Supports(FeatWireWrites). A server that advertised its features without it is
// refused before a round trip; one that did not advertise is asked, and its stBadReq is reported as
// ErrWireWritesUnsupported. Neither falls back to text: text would write a different value for
// exactly the ads these ops exist for.

// ErrWireWritesUnsupported reports that the server does not accept wire-form writes (its build
// predates FeatWireWrites). Nothing was written. The text forms remain, for values old-ClassAd
// text can hold.
var ErrWireWritesUnsupported = errors.New("dbrpc: the server does not accept wire-form writes (it predates the wirewrites feature)")

// AdWire is one keyed ad for NewClassAdBatchWire.
type AdWire struct {
	Key string
	Ad  *classad.ClassAd
}

// refuseWireWrites returns ErrWireWritesUnsupported when the server advertised that it lacks them.
func (c *Client) refuseWireWrites() error {
	if c.Supports(FeatWireWrites) == SupportNo {
		return fmt.Errorf("%w; the server advertised its features and this was not among them", ErrWireWritesUnsupported)
	}
	return nil
}

// encodeWireAd is the wire record an ad crosses as.
func encodeWireAd(ad *classad.ClassAd) []byte {
	return wire.EncodeInline(nil, ad.AST())
}

// wireWriteStatus maps a wire-form write's reply status to its error.
func wireWriteStatus(status int32, body *reader) error {
	switch status {
	case stOK:
		return nil
	case stBadReq:
		return ErrWireWritesUnsupported
	}
	return statusErr(status, body)
}

// ArchiveAppendWire is ArchiveAppend with the ad sent as a wire record, so any value it holds is
// appended as it is. See ErrWireWritesUnsupported for a server without it.
func (c *Client) ArchiveAppendWire(ctx context.Context, name string, ad *classad.ClassAd) error {
	if err := c.refuseWireWrites(); err != nil {
		return err
	}
	b := encodeWireAd(ad)
	status, body, err := c.callCtx(ctx, func(id uint64) []byte {
		return putBytes(putStr(req(id, opArchiveAppendWire), name), b)
	})
	if err != nil {
		return err
	}
	return wireWriteStatus(status, body)
}

// NewClassAdWire is NewClassAd with the ad sent as a wire record, so any value it holds is stored
// as it is. See ErrWireWritesUnsupported for a server without it.
func (t *Tx) NewClassAdWire(ctx context.Context, key string, ad *classad.ClassAd) error {
	if err := t.c.refuseWireWrites(); err != nil {
		return err
	}
	b := encodeWireAd(ad)
	status, body, err := t.c.callCtx(ctx, func(id uint64) []byte {
		return putBytes(putStr(putU64(req(id, opNewAdWire), t.id), key), b)
	})
	if err != nil {
		return err
	}
	return wireWriteStatus(status, body)
}

// NewClassAdBatchWire is NewClassAdBatch with each ad sent as a wire record: one round trip for
// the batch, the rejected ads returned by index and the rest applied. The whole request must fit
// the transport's message limit, so a caller writing many ads sends them in batches.
func (t *Tx) NewClassAdBatchWire(ctx context.Context, items []AdWire) ([]AdReject, error) {
	if len(items) == 0 {
		return nil, nil
	}
	if err := t.c.refuseWireWrites(); err != nil {
		return nil, err
	}
	enc := make([][]byte, len(items))
	for i, it := range items {
		enc[i] = encodeWireAd(it.Ad)
	}
	status, body, err := t.c.callCtx(ctx, func(id uint64) []byte {
		b := putI32(putU64(req(id, opNewAdBatchWire), t.id), int32(len(items)))
		for i, it := range items {
			b = putBytes(putStr(b, it.Key), enc[i])
		}
		return b
	})
	if err != nil {
		return nil, err
	}
	if err := wireWriteStatus(status, body); err != nil {
		return nil, err
	}
	return parseAdBatchReply(body, 0, nil), nil
}

// --- server ---

// decodeWireWrite reads a wire-form write's ad and checks it as the text path checks a parsed one.
// A record this decoder cannot read -- malformed, or holding a sealed value, which no client can
// legitimately send -- is refused.
func decodeWireWrite(op, key string, b []byte) (*classad.ClassAd, error) {
	a, err := wire.DecodeInline(b)
	if err != nil {
		return nil, fmt.Errorf("%s %s: decoding the wire ad: %w", op, key, err)
	}
	ad := classad.FromAST(a)
	if err := wire.CheckDepth(ad.AST()); err != nil {
		return nil, fmt.Errorf("%s %s: %w", op, key, err)
	}
	return ad, nil
}

// archiveAppendWire answers opArchiveAppendWire.
func (s *Server) archiveAppendWire(reqID uint64, r *reader) []byte {
	name := r.str()
	b := r.bytesRef()
	if r.err != nil {
		return respBad(reqID)
	}
	a, ok := s.cat.ArchiveTable(name)
	if !ok {
		return respErr(reqID, "no such archive: "+name)
	}
	ad, err := decodeWireWrite("ArchiveAppend", name, b)
	if err == nil {
		err = a.Append(ad)
	}
	if err != nil {
		return respErr(reqID, refusalMsg(err))
	}
	return resp(reqID, stOK)
}

// newAdWire answers opNewAdWire, under the transaction's lock.
func (s *Server) newAdWire(reqID uint64, r *reader, st *serverTxn) []byte {
	key := r.str()
	b := r.bytesRef()
	if r.err != nil {
		return respBad(reqID)
	}
	if msg := systemKeyRefusal("NewClassAd", key); msg != "" {
		return respErr(reqID, msg)
	}
	ad, err := decodeWireWrite("NewClassAd", key, b)
	if err != nil {
		return respErr(reqID, refusalMsg(err))
	}
	s.bufferWireAd(st, key, ad, b)
	return resp(reqID, stOK)
}

// newAdBatchWire answers opNewAdBatchWire, under the transaction's lock: an ad that cannot be
// read or written is rejected by index and skipped, as opNewAdBatch does.
func (s *Server) newAdBatchWire(reqID uint64, r *reader, st *serverTxn) []byte {
	n := r.i32()
	if r.err != nil || n < 0 {
		return respBad(reqID)
	}
	var rejIdx []int32
	var rejMsg []string
	for i := int32(0); i < n; i++ {
		key := r.str()
		b := r.bytesRef()
		if r.err != nil {
			return respBad(reqID)
		}
		if msg := systemKeyRefusal("NewClassAd", key); msg != "" {
			rejIdx, rejMsg = append(rejIdx, i), append(rejMsg, msg)
			continue
		}
		ad, err := decodeWireWrite("NewClassAd", key, b)
		if err != nil {
			rejIdx, rejMsg = append(rejIdx, i), append(rejMsg, refusalMsg(err))
			continue
		}
		s.bufferWireAd(st, key, ad, b)
	}
	out := putI32(resp(reqID, stOK), int32(len(rejIdx)))
	for i := range rejIdx {
		out = putStr(putI32(out, rejIdx[i]), rejMsg[i])
	}
	return out
}

// bufferWireAd writes ad into the transaction and records it for a propose hook, with its wire
// record alongside the old-ClassAd text the hook has always been given.
func (s *Server) bufferWireAd(st *serverTxn, key string, ad *classad.ClassAd, b []byte) {
	st.tx.NewClassAd(key, ad)
	st.wrote = true
	if s.propose != nil {
		st.record(s, WriteOp{Kind: WriteNewClassAd, Key: key, Value: ad.MarshalOldWithPrivate(),
			Wire: append([]byte(nil), b...)})
	}
}
