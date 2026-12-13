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
// the same authorization, table gating, system-key refusal and depth check. One check is theirs
// alone: every top-level attribute name must be one old-ClassAd text can write and read back as
// itself, since a text op can create no other and every text rendering of the ad depends on it.
//
// What is stored is exact; what is rendered as text is not. A text read of the ad (QueryRaw,
// Query, the text watch) and the old-ClassAd Value a propose hook is given render a string holding
// a newline as old-ClassAd text renders it, which does not read back as the same value. A reader
// that needs the value exactly uses a wire-form read.
//
// A client gates on Supports(FeatArchiveAppendWire) and Supports(FeatWireWrites). A server that
// advertised its features without one is refused before a round trip; one that did not advertise
// is asked, and its stBadReq is reported as ErrWireWritesUnsupported. Neither falls back to text:
// text would write a different value for exactly the ads these ops exist for.

// ErrWireWritesUnsupported reports that the server does not accept a wire-form write: its build
// predates the op, or (for NewClassAd) its propose hook replicates only old-ClassAd text. Nothing
// was written. The text forms remain, for values old-ClassAd text can hold.
var ErrWireWritesUnsupported = errors.New("dbrpc: the server does not accept this wire-form write")

// AdWire is one keyed ad for NewClassAdBatchWire.
type AdWire struct {
	Key string
	Ad  *classad.ClassAd
}

// wireWritesRefusedPrefix opens the message of a server's refusal of a wire-form write it does not
// take, which the client maps to ErrWireWritesUnsupported.
const wireWritesRefusedPrefix = "wire writes unsupported: "

// refuseWireWrites returns ErrWireWritesUnsupported when the server advertised that it lacks f.
func (c *Client) refuseWireWrites(f Feature) error {
	if c.Supports(f) == SupportNo {
		return fmt.Errorf("%w; the server advertised its features and %q was not among them", ErrWireWritesUnsupported, f)
	}
	return nil
}

// encodeWireAd is the wire record an ad crosses as.
func encodeWireAd(ad *classad.ClassAd) []byte {
	return wire.EncodeInline(nil, ad.AST())
}

// wireWriteStatus maps a wire-form write's reply status to its error. stBadReq means the server
// does not know the op only when it did not say it does; from one that advertised f it is a
// malformed request like any other.
func (c *Client) wireWriteStatus(f Feature, status int32, body *reader) error {
	switch status {
	case stOK:
		return nil
	case stBadReq:
		if c.Supports(f) != SupportYes {
			return ErrWireWritesUnsupported
		}
	}
	return statusErr(status, body)
}

// ArchiveAppendWire is ArchiveAppend with the ad sent as a wire record, so any value it holds is
// appended as it is. See ErrWireWritesUnsupported for a server without it.
func (c *Client) ArchiveAppendWire(ctx context.Context, name string, ad *classad.ClassAd) error {
	if err := c.refuseWireWrites(FeatArchiveAppendWire); err != nil {
		return err
	}
	b := encodeWireAd(ad)
	status, body, err := c.callCtx(ctx, func(id uint64) []byte {
		return putBytes(putStr(req(id, opArchiveAppendWire), name), b)
	})
	if err != nil {
		return err
	}
	return c.wireWriteStatus(FeatArchiveAppendWire, status, body)
}

// NewClassAdWire is NewClassAd with the ad sent as a wire record, so any value it holds is stored
// as it is. See ErrWireWritesUnsupported for a server without it.
func (t *Tx) NewClassAdWire(ctx context.Context, key string, ad *classad.ClassAd) error {
	if err := t.c.refuseWireWrites(FeatWireWrites); err != nil {
		return err
	}
	b := encodeWireAd(ad)
	status, body, err := t.c.callCtx(ctx, func(id uint64) []byte {
		return putBytes(putStr(putU64(req(id, opNewAdWire), t.id), key), b)
	})
	if err != nil {
		return err
	}
	return t.c.wireWriteStatus(FeatWireWrites, status, body)
}

// NewClassAdBatchWire is NewClassAdBatch with each ad sent as a wire record: one round trip for
// the batch, the rejected ads returned by index and the rest applied. The whole request must fit
// the transport's message limit, so a caller writing many ads sends them in batches.
func (t *Tx) NewClassAdBatchWire(ctx context.Context, items []AdWire) ([]AdReject, error) {
	if len(items) == 0 {
		return nil, nil
	}
	if err := t.c.refuseWireWrites(FeatWireWrites); err != nil {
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
	if err := t.c.wireWriteStatus(FeatWireWrites, status, body); err != nil {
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
	for _, attr := range a.Attributes {
		if !oldTextName(attr.Name) {
			return nil, fmt.Errorf("%s %s: attribute name %q cannot be written as old-ClassAd text", op, key, attr.Name)
		}
	}
	ad := classad.FromAST(a)
	if err := wire.CheckDepth(ad.AST()); err != nil {
		return nil, fmt.Errorf("%s %s: %w", op, key, err)
	}
	return ad, nil
}

// oldTextName reports whether name, as a top-level attribute, is one old-ClassAd text writes and
// reads back as itself -- the only names a text write can create. A plain identifier is; anything
// else is asked of the old-ClassAd parser, after refusing outright the empty name and control
// characters, which no line of text can carry as a name.
func oldTextName(name string) bool {
	if name == "" {
		return false
	}
	plain := true
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c < 0x20 || c == 0x7f:
			return false
		case c == '_', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9' && i > 0:
		default:
			plain = false
		}
	}
	if plain {
		return true
	}
	ad, err := classad.ParseOld(name + " = 0")
	if err != nil {
		return false
	}
	attrs := ad.AST().Attributes
	return len(attrs) == 1 && attrs[0].Name == name
}

// archiveAppendWire answers opArchiveAppendWire.
func (s *Server) archiveAppendWire(ctx context.Context, reqID uint64, r *reader) []byte {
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
	if rs := writeRows(ctx, name); err == nil && rs != nil {
		if refused := rowWriteRefusal(reqID, name, phaseInsert, "", rs, ad); refused != nil {
			return refused
		}
	}
	if err == nil {
		err = a.Append(ad)
	}
	if err != nil {
		return respErr(reqID, refusalMsg(err))
	}
	return resp(reqID, stOK)
}

// refuseWireNewAd is the refusal of a wire-form NewClassAd by a server whose propose hook replicates
// only old-ClassAd text, or nil when the server takes them.
func (s *Server) refuseWireNewAd(reqID uint64) []byte {
	if s.acceptsWireNewAds() {
		return nil
	}
	return respErr(reqID, wireWritesRefusedPrefix+
		"this server replicates NewClassAd writes as old-ClassAd text, which cannot hold every value a wire-form write can")
}

// newAdWire answers opNewAdWire, under the transaction's lock.
func (s *Server) newAdWire(reqID uint64, r *reader, st *serverTxn) []byte {
	if refused := s.refuseWireNewAd(reqID); refused != nil {
		return refused
	}
	key := r.str()
	b := r.bytesRef()
	if r.err != nil {
		return respBad(reqID)
	}
	if msg := systemKeyRefusal("NewClassAd", key); msg != "" {
		return respErr(reqID, msg)
	}
	if st.hiddenWrite(key, false) {
		return rowHiddenRefusal(reqID, st.table, key)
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
	if refused := s.refuseWireNewAd(reqID); refused != nil {
		return refused
	}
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
		if st.hiddenWrite(key, false) {
			rejIdx, rejMsg = append(rejIdx, i), append(rejMsg, rowHiddenMsg(st.table, key))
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
	} else {
		st.touch(key, WriteNewClassAd)
	}
}
