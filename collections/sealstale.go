package collections

import (
	"os"
	"sync/atomic"

	"github.com/PelicanPlatform/classad/collections/wire"
)

// A record encoded under one sealing policy and stored under a wider one.
//
// A write is encoded before it is stored: a transaction's PutOld when it is buffered, a collapse when
// it materializes its chain, every other write a moment before its shard lock is taken. If the policy
// is widened in between, the bytes can hold a newly named attribute unsealed. When the store takes
// them after a seal migration has certified it clean under the widened policy, nothing would ever
// look at them again: sealCopyPending is false, and every later pass stops at the marker.
//
// So each write carries the sealGen it was encoded under, and the shard compares it with the current
// one under its write lock, where the record lands. Equal is the common case and costs one atomic load.
// Different means a widen came in between, and the record is sealed under the current policy before it
// is stored (freshSealBody). Doing it under the lock leaves no window: a widen after the comparison is
// a widen after the record is in its segment, and any pass that starts after the widen examines it.

// resealedAtApply counts records sealed under the current policy as they were stored, because the
// policy was widened after they were encoded.
var resealedAtApply atomic.Int64

// applyResealDisabled turns off the apply-time check, so a test can reach the seal migration's own
// checks with a record that was encoded before a widen. Production leaves it false.
var applyResealDisabled atomic.Bool

// freshSealBody returns body -- a record stored under codec, as is when raw, and encoded while sealGen
// was gen -- in the form it must be stored in now, and whether that form is raw. The caller holds the
// shard write lock.
//
// When the generation has not moved, body is returned as it is. When it has, a value the current
// policy seals that body holds unsealed is sealed (wire.AppendAdInlineSealedErr, which needs no read of
// anything already sealed) and the record recompressed. A record that will not decompress or seal is
// stored as it is, and the store's certification withdrawn (uncertifySealLocked) so the next pass
// looks at it.
func (c *Collection) freshSealBody(body []byte, codec Codec, raw bool, gen uint64) ([]byte, bool) {
	if c.sealGen.Load() == gen || !c.SealsValues() || applyResealDisabled.Load() {
		return body, raw
	}
	w := body
	if !raw {
		var err error
		if w, err = codec.Decompress(nil, body); err != nil {
			c.uncertifySeal()
			return body, raw
		}
	}
	if !c.recordHasUnsealedValue(nil, w) {
		return body, raw
	}
	sealed, _, err := wire.AppendAdInlineSealedErr(nil, wire.Ad(w), c.shouldEncrypt, c.sealer)
	if err != nil {
		c.uncertifySeal()
		return body, raw
	}
	resealedAtApply.Add(1)
	out, f := storeBody(codec, nil, sealed, c.rawWhole())
	return out, f != 0
}

// uncertifySeal withdraws the store's certification that no value the policy seals is stored unsealed:
// it advances sealGen, so a pass in progress does not certify (see certifySealMigration) and the copy
// paths seal again (see sealCopyPending), and removes the marker, so the next pass runs.
func (c *Collection) uncertifySeal() {
	c.sealMarkerMu.Lock()
	defer c.sealMarkerMu.Unlock()
	c.sealGen.Add(1)
	if c.dir != "" {
		_ = os.Remove(c.sealMigrationPath()) //nolint:errcheck // absent is the state wanted
	}
}

// freshSealPut is freshSealBody for a direct write, rewriting p in place so its watch event carries
// the stored bytes. The caller holds the shard write lock.
func (sh *shard) freshSealPut(p *pendingPut) {
	if sh.freshSeal == nil {
		return
	}
	body, raw := sh.freshSeal(p.ad, p.codec, p.hdrFlags&rawFlag != 0, p.sealGen)
	p.ad = body
	if raw {
		p.hdrFlags |= rawFlag
	} else {
		p.hdrFlags &^= rawFlag
	}
}

// freshSealWrite is freshSealBody for a transaction's write, rewriting w in place. The caller holds the
// shard write lock.
func (sh *shard) freshSealWrite(w *txnWrite) {
	if sh.freshSeal == nil || w.del {
		return
	}
	w.ad, w.raw = sh.freshSeal(w.ad, w.codec, w.raw, w.sealGen)
}
