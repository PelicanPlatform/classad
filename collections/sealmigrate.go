package collections

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PelicanPlatform/classad/collections/wire"
)

// Migrating a store written before private attributes were sealed.
//
// Sealing is applied at ENCODE time, so turning it on protects new writes and leaves everything already
// on disk exactly as it was: a ClaimId written last week is still a plaintext string literal in its
// segment. Nothing reports that -- reads work, queries work -- so without this pass a store would sit
// half-protected indefinitely, and the operator would have no way to tell.
//
// The pass rewrites each segment that still holds an unsealed value through the ordinary reseal path,
// which re-encodes every record under the current codec and hot set, and therefore under the current
// sealer.
//
// Three properties, in the order they matter:
//
//   - IDEMPOTENT, because the candidate test is the data itself rather than bookkeeping. A segment is a
//     candidate only if it actually contains a value that should be sealed and is not, so a re-run after
//     a crash re-examines everything and rewrites only what is left. There is no state to disagree with
//     the store.
//   - CRASH-SAFE, because each segment is replaced whole: the reseal writes a new file and the swap
//     installs it under the shard lock, so an interrupted run leaves every segment either fully migrated
//     or untouched. A partly-written replacement is never installed.
//   - RESUMABLE follows from the first two, with one record: the dictionary rotation below. A pass
//     that does not finish leaves sealed-attrs.progress naming the policy and the dictionaries it is
//     retiring, and the next pass for that policy keeps them instead of rotating again -- a second
//     rotation would make every segment the first pass rewrote a candidate once more. The marker
//     below is only an optimization -- deleting it costs a scan, not correctness; deleting the
//     record costs a rotation and the rewrite of every segment on the dictionary it replaces.
//
// A trained compression dictionary is part of what has to be migrated. Its content is literally a
// concatenation of sampled records, so one trained while values were in the clear holds those values,
// and resealing the records under it -- or leaving it in dicts/attic, where pruning normally keeps a
// retired one -- keeps them on disk. A pass that runs therefore retrains from sealed samples, rewrites
// every segment still on an older dictionary, and deletes the older ones outright. Which dictionaries
// saw plaintext cannot be told from their bytes, so every one that predates the pass is treated as if
// it had.

// sealMigrationMarker records that a full pass found nothing left to migrate. Its absence costs one scan
// of the sealed segments at open; its presence skips that. It is written only after a clean pass, so a
// crash mid-pass simply leaves it absent.
//
// Its content names what the pass established (see sealMigrationStamp), and a marker whose content
// differs counts as absent. A marker that only existed would vouch for a policy it never checked: an
// attribute added to the encrypted set after the pass ran, or a pass whose detection was later found
// wrong, would both be skipped for good.
const sealMigrationMarker = "sealed-attrs.done"

// sealMigrateHook is a test seam, run with no lock held at the two points where a concurrent commit
// changes what the pass has to do: "collapsed", between the collapse and the shard loop, where a commit
// can leave a live delta; and "resealed", between a shard's rewrite and its swap, where a commit can
// supersede a record that has already been copied. Production leaves it nil.
var sealMigrateHook func(stage string)

// sealMigrationVersion is bumped whenever a store marked by an earlier build may still hold values this
// one would seal -- a detection fix, or a change to what classad.IsPrivateAttribute covers -- so that
// every such store runs the pass once more on upgrade.
//
// 2: version 1 treated any non-literal value as sealed, so an expression in an encrypted attribute was
// left in the clear, as was every value in a segment holding a delta record or columnar payload; and it
// resealed under a dictionary that could hold plaintext.
const sealMigrationVersion = 2

// MigrateSealedOptions configures one MigrateSealedAttrsWith pass. The zero value is usable.
type MigrateSealedOptions struct {
	// Workers bounds the concurrent segment rewrites; <= 0 takes a default derived from GOMAXPROCS.
	// Rewriting is decompress + re-encode + compress per record, so it is CPU-bound and worth
	// parallelizing on a store with many segments -- but each rewrite also holds a whole new segment
	// in memory, which is why it is bounded rather than one goroutine per segment.
	Workers int
	// ReportProgress reports the pass through OpenProgressHook as phase OpenSealMigrate, with the
	// collection's directory as Dir. For a caller that runs the pass as part of opening the store,
	// where it can be most of the open and would otherwise be its one silent stretch.
	ReportProgress bool
}

// MigrateSealedResult reports one MigrateSealedAttrsWith pass.
type MigrateSealedResult struct {
	// Rewritten is how many segments the pass rewrote; Examined, how many it looked at in all.
	Rewritten int
	Examined  int
	// Complete reports that the store holds nothing the current policy seals in the clear and the
	// marker says so, so later passes cost a file read until the policy widens. When it is false the
	// next pass resumes: a shard skipped for a live delta, a segment that would not rewrite, a stop,
	// a policy widened mid-pass, or a value left unsealed in a segment written while the pass ran
	// leave work behind, and only that work is redone.
	Complete bool
	// Resumed reports that the pass continued one an earlier pass left incomplete under the same
	// policy, keeping the dictionary that pass rotated to rather than rotating again.
	Resumed bool
}

// MigrateSealedAttrs rewrites every sealed segment that still holds a value this collection would seal,
// so a store written before sealing was turned on stops carrying private attributes in the clear.
// Returns the number of segments rewritten. See MigrateSealedAttrsWith.
func (c *Collection) MigrateSealedAttrs(workers int) int {
	return c.MigrateSealedAttrsWith(MigrateSealedOptions{Workers: workers}).Rewritten
}

// MigrateSealedAttrsWith is MigrateSealedAttrs with its options and a full report.
//
// Safe to call on a store that needs nothing: the scan finds no candidate and it rewrites nothing.
// Safe to call twice, and safe to interrupt (see the file comment). A collection with no sealer, or no
// persistence, has nothing to migrate.
//
// An incomplete pass is resumed rather than repeated. The pass records, before its first rewrite, the
// policy it is for and the lowest dictionary id it did not create (sealed-attrs.progress, the record
// an archive's migration keeps). Without it, every pass that did not finish -- one shard holding a
// live delta that will not collapse is enough -- was followed by one that rotated the dictionary
// again, which made every segment the previous pass had just rewritten a candidate once more: each
// start rewrote the whole store and still could not finish.
func (c *Collection) MigrateSealedAttrsWith(opts MigrateSealedOptions) MigrateSealedResult {
	if c.sealer == nil || c.dir == "" {
		return MigrateSealedResult{Complete: true} // nothing to seal with, or nothing durable to rewrite
	}
	// The policy this pass establishes, read once: the explicit set can be widened while the pass
	// runs (SetEncryptedAttrs), and records copied before the widen are not sealed under it. So the
	// marker names the policy the pass started under, and the store is certified clean only for that
	// generation -- a widen during the pass leaves it uncertified, and the next pass runs.
	gen := c.sealGen.Load()
	stamp := c.sealMigrationStamp()
	if c.sealMarkerCertifies(stamp) {
		c.sealCleanGen.Store(int64(gen))
		return MigrateSealedResult{Complete: true}
	}
	c.maintMu.Lock()
	defer c.maintMu.Unlock()

	workers := opts.Workers
	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0)
		if workers > 4 {
			workers = 4 // each worker holds a segment's worth of rewritten records
		}
	}
	// Collapse first, for the same reason every other rewrite does: this pass retires the active
	// segment below, and a live delta caught in it would be sealed somewhere no collapse looks.
	// Worse here than elsewhere -- resealSegmentsAs REFUSES a segment holding a live delta, so the
	// segment is not migrated either, and the pass reports success having both stranded the
	// fragment and left the legacy bytes it exists to remove.
	c.collapseBeforeRewrite()
	if sealMigrateHook != nil {
		sealMigrateHook("collapsed")
	}
	codec, retiredBelow, retiring, resumed := c.sealMigrationDict(stamp)
	res := MigrateSealedResult{Resumed: resumed}
	// complete stays true only if every candidate was rewritten and installed. Anything less leaves
	// plaintext behind, and the marker must not say otherwise.
	complete := true

	// Every shard's segments first, then one pool over all of them. Rewriting shard by shard capped
	// the parallelism at one shard's segment count and waited on each shard's slowest rewrite.
	type sealJob struct {
		sh      *shard
		src     *segment
		carries bool
	}
	var jobs []sealJob
	for _, sh := range c.shards {
		if c.maintStopping() {
			// Nothing is mid-rewrite yet. What is left is the next pass's, and the marker stays
			// unwritten.
			complete = false
			break
		}
		sh.mu.Lock()
		// Refuse to retire an active segment that still holds a live delta: the collapse above
		// runs off the shard lock, so a commit can land between it and here. Skipping the shard
		// leaves it for the next run; retiring it strands the fragment permanently.
		//
		// The same test covers every sealed segment of the shard, because the reseal DROPS
		// superseded delta records: with no live delta anywhere in the shard, each current version
		// is a whole record and nothing reads a superseded fragment, but a live delta in one segment
		// still needs the superseded ones before it, wherever they sit.
		if shardHasLiveDelta(sh) {
			sh.mu.Unlock()
			migrateSkippedLiveDelta.Add(1)
			complete = false
			continue
		}
		// Retire the active segment from the write path so it is migrated too, exactly as the dict
		// reseal does. On reopen the last segment becomes the write target again, and its records are
		// the LEGACY ones -- skipping it left a store that reported a successful migration with
		// plaintext still in it, which is the failure this pass exists to prevent. writeRecord
		// allocates a fresh segment when act is nil, so the next write is unaffected.
		sh.act = nil
		var mine []sealJob
		for _, s := range sh.segs {
			if s != nil && s.used > 0 {
				// A segment whose trailer carries a copy of a dictionary the pass is replacing is
				// rewritten too: the copy is that dictionary's bytes, and deleting dicts/ alone would
				// leave them there.
				mine = append(mine, sealJob{sh: sh, src: s, carries: retiring && segCarriesDictBelow(s, retiredBelow)})
			}
		}
		horizonNeed := sh.commitSeq
		sh.mu.Unlock()
		// Each rewritten segment replaces its source whole, and crash recovery reads stamps
		// against the source's records: the durable horizon must cover them before any swap (see
		// horizon.go). A shard whose horizon cannot be raised is left for the next run.
		if !c.raiseHorizon(sh, horizonNeed) {
			complete = false
			continue
		}
		jobs = append(jobs, mine...)
	}

	// Scan and rewrite off the shard locks; only each swap takes its shard's. A segment is swapped as
	// soon as its rewrite is done, so a crash or a stop part way through keeps every finished one.
	prog := newSealMigrateProgress(opts.ReportProgress, c.dir, len(jobs))
	// covered is every segment the pass examined or wrote: the job list, and each rewrite it
	// installed. Anything else in a shard afterwards came into being while the pass ran and is
	// checked before the marker is written (see leftOutsidePass).
	covered := make(map[*segment]struct{}, 2*len(jobs))
	for _, j := range jobs {
		covered[j.src] = struct{}{}
	}
	var (
		wg  sync.WaitGroup
		sem = make(chan struct{}, workers)
		mu  sync.Mutex // guards res, complete and covered
	)
	for _, j := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			defer prog.step()
			if c.maintStopping() {
				mu.Lock()
				complete = false
				mu.Unlock()
				return
			}
			rewrite := c.onRetiredDict(j.src, retiring, retiredBelow) || j.carries ||
				c.segmentHasUnsealedValue(j.src, j.src.used)
			ok := true
			var dst *segment
			if rewrite {
				dst = c.resealOneSegment(j.sh, j.src, codec)
				ok = dst != nil && c.swapResealed(j.sh, j.src, dst)
			}
			mu.Lock()
			res.Examined++
			if rewrite && ok {
				res.Rewritten++
				covered[dst] = struct{}{}
			}
			if !ok {
				complete = false
			}
			mu.Unlock()
		}()
	}
	wg.Wait()

	// The job list was taken when each shard's active segment was retired, and writes went on while
	// the rewrites ran. Those writes land in a new active segment, and when one rolls, in segments
	// sealed since, none of which the list names. A new value is sealed when it is encoded, but a
	// record can also reach them as a copy -- the seal-time collapse of a delta chain whose base the
	// pass had not yet rewritten, say -- and a copy holds whatever its source held. So the pass is
	// complete only if those segments hold nothing unsealed either. Their size is bounded by what was
	// written during the pass.
	//
	// What this finds is left for the next pass -- the maintenance pass, after the one at open --
	// rather than rewritten here: chasing the write path under maintMu could go on as long as writes
	// do, holding off compaction and every other maintenance step meanwhile. The next pass converges
	// because, until the marker is written, the copy paths seal what they carry (see
	// sealCopyPending), so writes during it add nothing unsealed for it to find.
	if complete && c.leftOutsidePass(covered, retiring, retiredBelow) {
		complete = false
	}

	if res.Rewritten > 0 {
		// EVERY STRUCTURE THAT NAMES A (segment, offset) IS NOW STALE. A reseal re-encodes each record
		// and sizes the new segment exactly, so the same key sits at a different offset -- and the old
		// offset may be past the end of the new, smaller file.
		//
		// Leaving them stale did not read as corruption. A SCAN walks segments directly and was
		// perfectly fine, which is what the first version of this pass verified. A GET goes through the
		// directory and the bucket chain, so it read a header where there was none: usually a key
		// mismatch that ends the chain and reports the key MISSING (1998 of 2000, in the test below),
		// occasionally an offset past the mapping, which is a panic in a running daemon:
		//
		//	panic: runtime error: slice bounds out of range [:67269717] with capacity 148816
		//
		// Reindex rebuilds each segment's key sidecar from its actual contents and evicts that
		// segment's directory entries, so both lookup paths point at the new layout. This is the same
		// reconciliation the other two swap-a-rewritten-segment paths do (compaction, InternSealed);
		// this pass simply did not, which is the whole defect.
		c.reindexAfterCompaction()
	}
	if res.Rewritten > 0 || retiring {
		c.pruneDicts()
	}
	if complete && retiring && c.deleteDictsBelow(retiredBelow) {
		// Only once nothing references them: an incomplete pass leaves segments on an older
		// dictionary, and those still need it to be read. And a dictionary left behind -- still
		// registered because a scan pins a segment that used it, or an unlink that failed -- may
		// hold plaintext samples, so the marker must not certify the store over it. The record
		// keeps the bound, and the next pass resumes and deletes it without rotating again.
		complete = false
	}
	if complete && c.certifySealMigration(stamp, gen) {
		c.sealCleanGen.Store(int64(gen))
		// The marker now certifies what the progress file was for.
		_ = os.Remove(c.sealProgressPath()) //nolint:errcheck // a stale one names a policy the marker covers
		res.Complete = true
	}
	return res
}

// migrateUnsealedAfterPass counts seal migration passes that found a value left unsealed in a segment
// created while the pass ran, and so did not report Complete (see leftOutsidePass).
var migrateUnsealedAfterPass atomic.Int64

// migrateRetiredDictAfterPass counts seal migration passes that found a segment on, or carrying a copy
// of, a dictionary the pass retires once it was done rewriting, and so did not report Complete (see
// leftOutsidePass).
var migrateRetiredDictAfterPass atomic.Int64

// leftOutsidePass reports whether the store still holds something the pass exists to remove that its
// job list did not cover. covered is every segment the pass examined or wrote.
//
//   - A segment not in covered -- the active segment that replaced the one the pass retired, and any
//     sealed since -- holding a value the policy seals stored unsealed, or written under a dictionary
//     the pass retires.
//   - Any segment whose trailer carries a copy of a dictionary the pass retires. The dictionary replica
//     census (ensureDictReplicas) takes no maintMu, so it can add one while the pass runs, to a
//     segment the pass has already examined as easily as to a new one. The archive's pass makes the
//     same test of every segment (sealMigrationComplete).
//
// The dictionary tests read lists the shard lock guards and are cheap, so they run under it. The walk
// for unsealed values does not: it decompresses every record written during the pass, and a writer
// queued on the lock would stall the shard behind it. The segments to walk are pinned, and each one's
// extent read, under the lock, then walked off it. Records appended to the active segment after its
// extent was read are not walked, and need not be: when every record up to then holds nothing unsealed,
// a later record is either a new value, sealed when it is encoded (freshSealBody covers one encoded
// before a widen), or a copy, and while the store is not certified the copy paths seal what they carry
// (sealCopyPending). A widen in the meantime is caught by the generation check in certifySealMigration.
func (c *Collection) leftOutsidePass(covered map[*segment]struct{}, retiring bool, retiredBelow uint32) bool {
	type walk struct {
		seg  *segment
		upto int
	}
	for _, sh := range c.shards {
		var walks []walk
		dict := false
		sh.mu.RLock()
		for _, s := range sh.segs {
			if s == nil || s.used == 0 {
				continue
			}
			if retiring && segCarriesDictBelow(s, retiredBelow) {
				dict = true
				break
			}
			if _, ok := covered[s]; ok {
				continue
			}
			if c.onRetiredDict(s, retiring, retiredBelow) {
				dict = true
				break
			}
			s.pin() // documented as "called under the shard read lock"
			walks = append(walks, walk{seg: s, upto: s.used})
		}
		sh.mu.RUnlock()
		unsealed := false
		if !dict {
			for _, w := range walks {
				if c.segmentHasUnsealedValue(w.seg, w.upto) {
					unsealed = true
					break
				}
			}
		}
		for _, w := range walks {
			w.seg.unpin()
		}
		switch {
		case dict:
			migrateRetiredDictAfterPass.Add(1)
			return true
		case unsealed:
			migrateUnsealedAfterPass.Add(1)
			return true
		}
	}
	return false
}

// sealMigrationDict returns the codec a pass reseals under and the dictionaries it retires: every
// trained dictionary with an id below retiredBelow, when retiring. A pass resuming one for the same
// policy keeps that pass's record; any other starts a migration, rotating the write codec to a
// dictionary trained from sealed samples (rotateDictForSeal), and records it before the first rewrite.
//
// A dictionary registered after the record was made is not retired on resume: the rotation trained it
// from sealed samples, and a retrain since resealed its samples under a policy at least as wide (a
// narrowing rewrites the record's policy, see narrowSealProgressLocked).
func (c *Collection) sealMigrationDict(stamp string) (codec Codec, retiredBelow uint32, retiring, resumed bool) {
	c.sealMarkerMu.Lock()
	prog := c.loadSealProgress()
	if prog != nil && prog.Stamp != stamp && sealStampCovers(prog.Stamp, stamp) {
		// Narrowed since the record was made: what it established under the wider set holds here.
		prog.Stamp = stamp
		c.saveSealProgress(prog)
	}
	c.sealMarkerMu.Unlock()
	if prog != nil && prog.Stamp == stamp {
		// Every id at or above the bound is taken to be clean, so no id below it may be issued
		// again: a dictionary registered there would be retired by the pass that registered it.
		c.dicts.reserveFrom(prog.RetiredBelow)
		codec = c.currentCodec()
		if id, ok := c.dicts.idFor(codec); prog.RetiredBelow > 0 && ok && id != 0 && id < prog.RetiredBelow {
			// Writing under a dictionary the migration retires: move off it, keeping the record's
			// bound, since every dictionary at or above it is clean.
			codec, _, _ = c.rotateDictForSeal()
		}
		return codec, prog.RetiredBelow, prog.RetiredBelow > 0, true
	}
	codec, retiredBelow, retiring = c.rotateDictForSeal()
	// Recorded under the policy in force now, if a narrowing landed since stamp was read: a record
	// naming a wider set than records were written under would vouch for them after a widen back.
	c.sealMarkerMu.Lock()
	rec := stamp
	if cur := c.sealMigrationStamp(); cur != stamp && sealStampCovers(stamp, cur) {
		rec = cur
	}
	c.saveSealProgress(&sealProgress{Version: sealProgressVersion, Stamp: rec, RetiredBelow: retiredBelow})
	c.sealMarkerMu.Unlock()
	return codec, retiredBelow, retiring, false
}

// narrowSealProgressLocked rewrites a migration's progress record to the policy want when the record's
// policy covers it, as narrowSealMarkerLocked does for the marker. A record left naming the wider set
// would be resumed after a widen back to it, trusting dictionaries trained while the set was narrower.
// The caller holds sealMarkerMu.
func (c *Collection) narrowSealProgressLocked(want string) {
	if c.dir == "" {
		return
	}
	prog := c.loadSealProgress()
	if prog != nil && prog.Stamp != want && sealStampCovers(prog.Stamp, want) {
		prog.Stamp = want
		c.saveSealProgress(prog)
	}
}

// swapResealed installs dst, the rewrite of src, in src's slot. It reports false, and drops dst, when
// the slot no longer holds src or src has become the write target again -- the same defence the dict
// transcode takes against a concurrent reseal or rotate. Supersedes that landed on src while dst was
// built are carried across under the swap's lock.
func (c *Collection) swapResealed(sh *shard, src, dst *segment) bool {
	if sealMigrateHook != nil {
		sealMigrateHook("resealed")
	}
	return c.commitSegmentRewrite(sh, []*segment{src}, dst, func() { carrySupersedes(src, dst) }, nil)
}

// sealMigrateProgress reports a pass's progress through OpenProgressHook from its concurrent workers.
// A nil one reports nothing.
type sealMigrateProgress struct {
	mu   sync.Mutex
	r    *openProgressReporter
	done int
}

func newSealMigrateProgress(report bool, dir string, total int) *sealMigrateProgress {
	if !report || OpenProgressHook == nil || total == 0 {
		return nil
	}
	return &sealMigrateProgress{r: newOpenProgress(dir, OpenSealMigrate, total)}
}

// step counts one segment examined, rewritten or not.
func (p *sealMigrateProgress) step() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.done++
	p.r.step(p.done)
	p.mu.Unlock()
}

// carrySupersedes marks superseded in dst every record that is superseded in src.
//
// The reseal appends every record as current. A mutable segment holds superseded versions beside
// current ones, so installing dst as built brought each of them back: every Get of an updated key
// returned its OLDEST copy, and a scan returned every version of it. Reading the flags here, under the
// shard lock, rather than when the records were copied also covers a commit that superseded a record
// after its copy was made -- the copy ran off the lock -- and the lock keeps any further stamp from
// landing in between.
func carrySupersedes(src, dst *segment) {
	type recID struct {
		seq uint64
		key string
	}
	at := make(map[recID]uint32)
	for off := uint32(0); off < uint32(dst.used); {
		tl := recTotalLen(dst.data, off)
		if tl == 0 {
			break
		}
		if !recIsMarker(dst.data, off) && recSuperseded(dst.data, off) == seqMax {
			at[recID{recSeq(dst.data, off), string(recKey(dst.data, off))}] = off
		}
		off += tl
	}
	for off := uint32(0); off < uint32(src.used); {
		if end, ok := src.damaged().skip(off); ok {
			off = end
			continue
		}
		tl := recTotalLen(src.data, off)
		if tl == 0 {
			break
		}
		if !recIsMarker(src.data, off) {
			if sup := recSuperseded(src.data, off); sup != seqMax {
				if d, ok := at[recID{recSeq(src.data, off), string(recKey(src.data, off))}]; ok {
					dst.supersedeRec(d, sup)
				}
			}
		}
		off += tl
	}
}

// shardHasLiveDelta reports whether any segment of sh holds a live delta record. Caller holds sh.mu.
func shardHasLiveDelta(sh *shard) bool {
	if segHasLiveDelta(sh.act) {
		return true
	}
	for _, s := range sh.segs {
		if s != nil && s != sh.act && segHasLiveDelta(s) {
			return true
		}
	}
	return false
}

// rotateDictForSeal replaces the write codec's trained dictionary with one trained from SEALED samples,
// when any trained dictionary is in use, and returns the codec the pass should reseal under. retiredBelow
// is the lowest dictionary id the pass did not create: every registered id below it predates the pass.
// rotated reports whether a replacement happened, which makes every segment on an older dictionary a
// candidate (see onRetiredDict).
//
// Training failing is not a reason to keep the old dictionary: the pass falls back to the base codec,
// which has none, and compression returns at the next retrain.
func (c *Collection) rotateDictForSeal() (codec Codec, retiredBelow uint32, rotated bool) {
	codec = c.currentCodec()
	if !c.trainedDictInUse() {
		return codec, 0, false
	}
	c.dicts.mu.Lock()
	retiredBelow = c.dicts.next
	c.dicts.mu.Unlock()
	if dict, err := TrainDict(c.sealedSamples(sealRotateSamples)); err == nil {
		if _, fresh, err := c.dicts.register(dict, NewZSTDCodec); err == nil {
			c.codec.Store(&codecHolder{fresh})
			c.lastDictBytes.Store(int64(len(dict)))
			c.lastRetrainUnix.Store(time.Now().UnixNano())
			return fresh, retiredBelow, true
		}
	}
	base, _ := c.dicts.codecFor(0)
	c.codec.Store(&codecHolder{base})
	return base, retiredBelow, true
}

// sealRotateSamples is how many records the replacement dictionary is trained from: the default sample
// size of a scheduled retrain.
const sealRotateSamples = 4096

// trainedDictInUse reports whether the write codec or any segment uses a trained dictionary (any
// registered id other than the base codec's 0).
func (c *Collection) trainedDictInUse() bool {
	trained := func(cd Codec) bool {
		id, ok := c.dicts.idFor(cd)
		return ok && id != 0
	}
	if trained(c.currentCodec()) {
		return true
	}
	for _, sh := range c.shards {
		sh.mu.RLock()
		for _, s := range sh.segs {
			if s != nil && s.used > 0 && trained(s.codec) {
				sh.mu.RUnlock()
				return true
			}
		}
		sh.mu.RUnlock()
	}
	return false
}

// onRetiredDict reports whether seg is compressed under a trained dictionary the pass is retiring: one
// with an id below retiredBelow.
func (c *Collection) onRetiredDict(seg *segment, retiring bool, retiredBelow uint32) bool {
	if !retiring {
		return false
	}
	id, ok := c.dicts.idFor(seg.codec)
	return ok && id != 0 && id < retiredBelow
}

// sealedSamples returns up to n recent records in inline wire form with every value this collection
// seals sealed. The sampler hands back an inline record's bytes as stored, which for a legacy record are
// plaintext -- and a dictionary's content IS its samples -- so each one is decoded and encoded afresh.
func (c *Collection) sealedSamples(n int) [][]byte {
	return c.resealSamples(c.CollectSamplesRecent(n, 0, 0))
}

// resealSamples re-encodes inline wire samples under the current sealing policy (see sealedSamples),
// dropping any that will not decode or seal.
func (c *Collection) resealSamples(raw [][]byte) [][]byte {
	out := raw[:0]
	for _, w := range raw {
		ad, err := c.decodeWire(w)
		if err != nil {
			continue // a sample that does not decode is left out, never kept as it was
		}
		enc, err := c.encodeAd(ad)
		if err != nil {
			continue // nor is one whose values will not seal: kept, it would be plaintext in the dictionary
		}
		out = append(out, enc)
	}
	return out
}

// deleteDictsBelow unlinks every dictionary file with an id below id that no registered codec still
// uses, from dicts/, dicts/attic/ and dicts/backup/. It reports whether any dictionary file below id
// is left: one still registered (a segment, or a segment file, still names it) or one whose unlink
// failed.
//
// This is the one place a dictionary is deleted rather than retired to the attic. The attic keeps a
// dictionary so a segment whose file name was mangled can still be decoded once repaired; here the
// dictionary may itself hold the plaintext the pass exists to remove, and keeping it would keep that.
// The backup directory holds content-addressed copies (<id>-<crc>.zst, see dictpreserve.go) of the
// same dictionaries, so it is swept by the same rule.
func (c *Collection) deleteDictsBelow(id uint32) (left bool) {
	c.dicts.mu.Lock()
	dir := c.dicts.dir
	live := make(map[uint32]bool, len(c.dicts.byID))
	for k := range c.dicts.byID {
		live[k] = true
	}
	c.dicts.mu.Unlock()
	if dir == "" {
		return false
	}
	for _, d := range []string{dir, filepath.Join(dir, "attic"), filepath.Join(dir, dictBackupDir)} {
		entries, err := os.ReadDir(d)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".zst") {
				continue
			}
			var n uint32
			// "%d" stops at the first non-digit, so it reads the id from "<id>.zst" and from a
			// backup's "<id>-<crc>.zst" alike.
			if _, err := fmt.Sscanf(e.Name(), "%d", &n); err != nil || n == 0 || n >= id {
				continue
			}
			if live[n] {
				left = true
				continue
			}
			if err := os.Remove(filepath.Join(d, e.Name())); err != nil && !os.IsNotExist(err) {
				left = true
			}
		}
	}
	return left
}

// segCarriesDictBelow reports whether seg's trailer carries a copy of a trained dictionary with an id
// below id (see dictreplica.go). The caller holds the shard lock: the list is appended to under it.
func segCarriesDictBelow(seg *segment, id uint32) bool {
	for _, got := range seg.carriedDicts {
		if got != 0 && got < id {
			return true
		}
	}
	return false
}

// segmentHasUnsealedValue reports whether seg holds any attribute this collection would seal, stored
// other than sealed -- which is exactly "was this record written before sealing was on for that
// attribute".
//
// It reads the segment's records directly and stops at the first hit: a store that needs migrating pays
// almost nothing to discover it, and a store that does not pays one pass.
//
// upto bounds the walk: seg.used for a sealed segment, and for the active one the extent read under the
// shard lock, since an append can extend it concurrently.
func (c *Collection) segmentHasUnsealedValue(seg *segment, upto int) bool {
	var buf []byte
	found := false
	for off := 0; off < upto && !found; {
		o := uint32(off)
		if end, ok := seg.damaged().skip(o); ok {
			off = int(end)
			continue
		}
		total := recTotalLen(seg.data, o)
		if total == 0 {
			break
		}
		// The FULL record: a columnarized segment keeps the values its schema covers in the
		// segment's columnar payload, not in the record, and reading only the stored bytes would
		// never see them.
		if !recIsMarker(seg.data, o) {
			w, err := c.recordWireIn(seg, seg.data, o, buf[:0])
			if err == nil {
				buf = w
				found = c.recordHasUnsealedValue(seg.dict.Load(), w)
			}
		}
		off += int(total)
	}
	return found
}

// recordHasUnsealedValue reports whether a record's STORED form holds a value this collection would seal
// in any form other than the sealed one.
//
// Sealed means the nEncrypted node and nothing else. The encoder seals whatever value an attribute
// holds, expressions included, so an unsealed value can be any node at all: a string, a list, a nested
// ad, a reference, or the unary minus over a literal that older builds stored for a negative number.
// Testing "is not a literal" instead reported every one of those as already sealed.
//
// It reads the raw wire deliberately. Converting the record first -- wireToInline, say -- would decode
// with the key and RE-SEAL on the way out, so a legacy plaintext value would come back sealed and this
// would report every segment clean: the check would mask exactly what it exists to find.
//
// Name resolution has to follow the record's own encoding: a segment-local dictionary resolves its ids,
// an inline record carries its names, and anything else resolves against the collection's global table.
// Getting that wrong is not a wrong answer, it is a nil dereference -- which is how the first version
// announced itself.
func (c *Collection) recordHasUnsealedValue(dict *segDictHandle, w []byte) bool {
	sealedAlready := func(name string, node []byte) bool {
		if !c.shouldEncrypt(name) {
			return true // not ours to seal
		}
		return wire.IsEncryptedNode(node)
	}
	found := false
	switch {
	case dict != nil:
		wire.Ad(w).ForEach(func(id uint32, node []byte) bool {
			if nm := dict.nameOf(segID(id)); nm != nil && !sealedAlready(string(nm), node) { //idspace:translate a dictionary-keyed record's wire key is a segID
				found = true
				return false
			}
			return true
		})
	case c.inline:
		wire.Ad(w).ForEachNamed(nil, func(name string, node []byte) bool {
			if !sealedAlready(name, node) {
				found = true
				return false
			}
			return true
		})
	default:
		wire.Ad(w).ForEach(func(id uint32, node []byte) bool {
			if name, ok := c.intern.Name(id); ok && !sealedAlready(name, node) {
				found = true
				return false
			}
			return true
		})
	}
	return found
}

func (c *Collection) sealMigrationPath() string { return filepath.Join(c.dir, sealMigrationMarker) }

// sealMigrationStamp is the marker content for the current policy: the pass version and the explicit
// encrypted-attribute set. The private attributes are compiled in, so the version covers them.
func (c *Collection) sealMigrationStamp() string {
	return sealStampFor(c.EncryptedAttrNames()) // case-folded and sorted, so the stamp is canonical
}

// sealStampFor is the marker content for an explicit set given case-folded and sorted.
func sealStampFor(names []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "sealed v%d\n", sealMigrationVersion)
	for _, name := range names {
		b.WriteString(name)
		b.WriteByte('\n')
	}
	return b.String()
}

// sealStampCovers reports whether a store certified clean under the stamp have is also clean under
// want: the same pass version, and every attribute want names is one have named. Clean means no value
// of a named attribute is stored other than sealed, so a narrower set is implied by a wider one.
func sealStampCovers(have, want string) bool {
	hv, hs := parseSealStamp(have)
	wv, ws := parseSealStamp(want)
	if hv == "" || hv != wv {
		return false
	}
	for n := range ws {
		if _, ok := hs[n]; !ok {
			return false
		}
	}
	return true
}

// parseSealStamp splits a stamp into its version line and its attribute set.
func parseSealStamp(s string) (string, map[string]struct{}) {
	lines := strings.Split(s, "\n")
	set := make(map[string]struct{}, len(lines))
	for _, l := range lines[1:] {
		if l != "" {
			set[l] = struct{}{}
		}
	}
	return lines[0], set
}

// sealMarkerCertifies reports whether the marker certifies the store clean under stamp: it names stamp,
// or a wider set of the same version. A wider one is narrowed to the current policy on the way, so that
// a later widen back to it is not taken as already done: records written while the set was narrower may
// hold those attributes in the clear.
func (c *Collection) sealMarkerCertifies(stamp string) bool {
	if c.dir == "" {
		return false
	}
	got, err := os.ReadFile(c.sealMigrationPath())
	if err != nil {
		return false
	}
	if string(got) == stamp {
		return true
	}
	if !sealStampCovers(string(got), stamp) {
		return false
	}
	c.markSealMigrationDone(string(got))
	return true
}

// narrowSealMarkerLocked rewrites the marker to the stamp of next when the marker certifies a set that
// covers next, before next is installed. Without it a narrowing followed by a widen back would find
// the old wider marker and skip the records written in between. A migration's progress record is
// narrowed the same way (narrowSealProgressLocked). The caller holds sealMarkerMu.
func (c *Collection) narrowSealMarkerLocked(next map[string]struct{}) {
	if c.dir == "" {
		return
	}
	names := make([]string, 0, len(next))
	for n := range next {
		names = append(names, n)
	}
	sort.Strings(names)
	want := sealStampFor(names)
	c.narrowSealProgressLocked(want) // a migration under way has no marker yet, only its record
	got, err := os.ReadFile(c.sealMigrationPath())
	if err != nil {
		return
	}
	if string(got) != want && sealStampCovers(string(got), want) {
		c.writeSealMarkerLocked(want)
	}
}

// sealMigrationDone reports whether the marker names exactly the current policy.
func (c *Collection) sealMigrationDone() bool {
	return c.sealMigrationDoneFor(c.sealMigrationStamp())
}

// sealMigrationDoneFor reports whether the marker records a clean pass under stamp.
func (c *Collection) sealMigrationDoneFor(stamp string) bool {
	if c.dir == "" {
		return false
	}
	got, err := os.ReadFile(c.sealMigrationPath())
	return err == nil && string(got) == stamp
}

// certifySealMigration is markSealMigrationDone for a pass that started under sealGen gen: it writes
// nothing when the policy was widened since, even back to the set stamp names. A set narrowed and then
// widened back during the pass leaves stamp covering the policy again, while a record written in between
// may hold an attribute of the restored set unsealed. A widen always advances sealGen (SetEncryptedAttrs
// does so under sealMarkerMu), so comparing it under the same lock leaves no window between the two.
func (c *Collection) certifySealMigration(stamp string, gen uint64) bool {
	if c.dir == "" {
		return false
	}
	c.sealMarkerMu.Lock()
	defer c.sealMarkerMu.Unlock()
	if c.sealGen.Load() != gen {
		return false
	}
	return c.markSealMigrationDoneLocked(stamp)
}

// markSealMigrationDone records a clean pass under stamp, the policy the pass ran under. What it writes
// is the CURRENT policy, and only when stamp covers it: a set narrowed during the pass is certified
// (clean under the wider set is clean under the narrower), while a set widened during the pass is not,
// and the next pass runs. It reports whether the marker now certifies the current policy. A failure to
// write it costs a rescan next time, which is why it is not reported: the store is correct either way.
func (c *Collection) markSealMigrationDone(stamp string) bool {
	if c.dir == "" {
		return false
	}
	c.sealMarkerMu.Lock()
	defer c.sealMarkerMu.Unlock()
	return c.markSealMigrationDoneLocked(stamp)
}

// markSealMigrationDoneLocked is markSealMigrationDone with sealMarkerMu held.
func (c *Collection) markSealMigrationDoneLocked(stamp string) bool {
	cur := c.sealMigrationStamp()
	if !sealStampCovers(stamp, cur) {
		return false
	}
	return c.writeSealMarkerLocked(cur)
}

// writeSealMarkerLocked atomically replaces the marker with stamp. The caller holds sealMarkerMu.
func (c *Collection) writeSealMarkerLocked(stamp string) bool {
	path := c.sealMigrationPath()
	if got, err := os.ReadFile(path); err == nil && string(got) == stamp {
		return true
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(stamp), 0o600); err != nil {
		return false
	}
	return os.Rename(tmp, path) == nil
}
