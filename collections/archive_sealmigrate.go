package collections

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// Sealing an archive's history after its policy widens, a budgeted slice per pass.
//
// A value is sealed when its record is encoded, so a record appended before an attribute joined the
// policy (SetEncryptedAttrs) -- or before the archive had a key at all -- keeps that attribute in the
// clear: in its segment, in the columns and remnant dictionary of a segment columnarized before the
// widen, and in any compression dictionary trained from such records, together with the copies of that
// dictionary in dicts/attic/, dicts/backup/ and segment trailers. A mutable table rewrites all of that at
// open (MigrateSealedAttrs). An archive cannot: a whole-history rewrite in one call is hours of I/O, so
// this pass spreads the same work over maintenance passes.
//
// What is recorded. The marker sealed-attrs.done (see sealMigrationStamp) certifies that the store
// holds no clear value of the policy it names; a narrower policy is certified by it too, so narrowing
// costs nothing. While a migration is under way, sealed-attrs.progress records the policy it is for,
// the lowest dictionary id the migration did not create (every trained dictionary below it may hold
// clear values, since a dictionary's content is its samples), and the segment files already found or
// made clean under that policy. Segment files are named by a counter that a rewrite advances, so a name
// once verified always names the same bytes; a merge or a rewrite produces a name the list does not
// hold, which is examined in its turn.
//
// Each pass examines at most MaxSegments segments (and MaxBytesPerPass of them). A segment that is on
// an old dictionary, or whose trailer carries a copy of one, is rewritten; any other is read back whole
// -- columns included -- and rewritten only if it holds a clear value the policy seals. Every rewrite
// goes through the staged swap merges use (commitSegmentRewrite), so a crash leaves either the source
// or its replacement, never half of each. The progress file is replaced atomically after each pass, and
// before the first rewrite, so an interrupted pass resumes at the next one -- a segment examined but not
// yet recorded is simply examined again.
//
// The active segment is taken last, once every sealed segment is clean: it is retired from the write
// path and rewritten if it holds a clear value or is on an old dictionary. Then the old dictionaries are
// deleted (not retired to the attic) and the marker is written, and every later pass costs one file
// read.

// SealMigrateOptions bounds one Archive.SealMigratePass. The zero value is usable.
type SealMigrateOptions struct {
	// MaxSegments bounds how many segments one pass examines. Each is read back whole; those that
	// hold a value the policy seals are also rewritten. Default defaultSealMigrateSegs.
	MaxSegments int
	// MaxBytesPerPass bounds the stored bytes of the segments one pass examines. Default
	// defaultSealMigrateBytes.
	MaxBytesPerPass int64
}

const (
	defaultSealMigrateSegs  = 16
	defaultSealMigrateBytes = 512 << 20
	sealProgressFile        = "sealed-attrs.progress"
	sealProgressVersion     = 1
)

func (o SealMigrateOptions) withDefaults() SealMigrateOptions {
	if o.MaxSegments <= 0 {
		o.MaxSegments = defaultSealMigrateSegs
	}
	if o.MaxBytesPerPass <= 0 {
		o.MaxBytesPerPass = defaultSealMigrateBytes
	}
	return o
}

// SealMigrateResult reports one pass.
type SealMigrateResult struct {
	// Examined is how many segments the pass read back.
	Examined int
	// Rewritten is how many of them it rewrote under the current policy.
	Rewritten int
	// Failed is how many rewrites did not complete; their sources are left in place.
	Failed int
	// Done reports that the archive holds nothing the current policy seals in the clear, and the
	// marker says so: later passes cost a file read until the policy widens again.
	Done bool
}

// sealProgress is the persisted state of a migration in progress.
type sealProgress struct {
	Version int `json:"version"`
	// Stamp is the policy the migration establishes (sealMigrationStamp).
	Stamp string `json:"stamp"`
	// RetiredBelow: every trained dictionary with a lower id predates the migration and is deleted
	// once no segment needs it.
	RetiredBelow uint32 `json:"retired_below"`
	// Verified lists the segment files, as "<shard>/<file>", found or made clean under Stamp.
	Verified []string `json:"verified"`
}

// SealMigratePass seals, a budgeted slice at a time, what the archive still holds in the clear under
// its current policy. See the file comment. Safe to call on an archive with nothing to do (it returns
// Done after a file read), with no key (Done), and concurrently with appends and queries.
func (a *Archive) SealMigratePass(opts SealMigrateOptions) SealMigrateResult {
	return a.c.sealMigratePass(opts.withDefaults())
}

// sealCand is one segment a pass may examine.
type sealCand struct {
	sh     *shard
	seg    *segment
	name   string
	forced bool // on an old dictionary or carrying one: rewritten without being read first
}

func (c *Collection) sealMigratePass(opts SealMigrateOptions) SealMigrateResult {
	if !c.SealsValues() || c.dir == "" || !c.appendOnly() {
		return SealMigrateResult{Done: true} // nothing is sealed here, or nothing is durable
	}
	gen := c.sealGen.Load()
	stamp := c.sealMigrationStamp()
	if c.sealMarkerCertifies(stamp) {
		c.sealCleanGen.Store(int64(gen))
		return SealMigrateResult{Done: true}
	}
	c.maintMu.Lock()
	defer c.maintMu.Unlock()

	prog := c.loadSealProgress()
	if prog != nil && prog.Stamp != stamp && sealStampCovers(prog.Stamp, stamp) {
		// Narrowed under a migration: what it verified under the wider set holds under this one,
		// and the dictionary it rotated to was trained from samples sealed under the wider set.
		prog.Stamp = stamp
		c.saveSealProgress(prog)
	}
	if prog != nil && prog.Stamp == stamp {
		c.dicts.reserveFrom(prog.RetiredBelow) // ids below the bound are retired: never reissue one
	}
	if prog == nil || prog.Stamp != stamp {
		// A new migration, or the policy changed under the last one: what it verified was verified
		// against another set. Every dictionary trained so far is suspect, so the write codec moves
		// to one trained from sealed samples and all older ones are marked for deletion.
		_, retiredBelow, rotated := c.rotateDictForSeal()
		if !rotated {
			// No trained dictionary is in use, but dicts/attic/ and dicts/backup/ may still hold
			// ones that were, and they are as suspect as any.
			c.dicts.mu.Lock()
			retiredBelow = c.dicts.next
			c.dicts.mu.Unlock()
		}
		prog = &sealProgress{Version: sealProgressVersion, Stamp: stamp, RetiredBelow: retiredBelow}
		// Before any rewrite: a restart must still know which dictionaries predate the migration,
		// since the ones it trains from here on are clean and must not be taken for them.
		c.saveSealProgress(prog)
	}
	verified := make(map[string]bool, len(prog.Verified))
	for _, n := range prog.Verified {
		verified[n] = true
	}
	oldDict := func(seg *segment) bool {
		id, ok := c.dicts.idFor(seg.codec)
		return ok && id != 0 && id < prog.RetiredBelow
	}

	// The candidates, in segment order. Segments on an old dictionary and unverified ones first; a
	// clean segment whose only fault is carrying a copy of an old dictionary is rewritten only once
	// no segment needs that dictionary any more, since until then the replica census puts a copy back.
	var primary, carryOnly []sealCand
	for i, sh := range c.shards {
		sh.mu.RLock()
		for _, seg := range sh.segs {
			if seg == nil || seg == sh.act || seg.used == 0 {
				continue
			}
			name := sealProgName(i, seg)
			od, carries := oldDict(seg), segCarriesDictBelow(seg, prog.RetiredBelow)
			switch {
			case od || !verified[name]:
				primary = append(primary, sealCand{sh: sh, seg: seg, name: name, forced: od || carries})
			case carries:
				carryOnly = append(carryOnly, sealCand{sh: sh, seg: seg, name: name, forced: true})
			}
		}
		if act := sh.act; act != nil && act.used > 0 && oldDict(act) {
			// The active segment needs an old dictionary too; carried copies must wait for it.
			carryOnly = nil
		}
		sh.mu.RUnlock()
	}
	if len(carryOnly) > 0 {
		for _, cd := range primary {
			if cd.forced && oldDict(cd.seg) {
				carryOnly = nil // these go first; the carried copies on a later pass
				break
			}
		}
	}

	var res SealMigrateResult
	var spent int64
	pending := false
	changed := false
	budgetLeft := func() bool { return res.Examined < opts.MaxSegments && spent < opts.MaxBytesPerPass }
	examine := func(cd sealCand, upto int) {
		res.Examined++
		spent += int64(upto)
		if !cd.forced && !c.segmentHasUnsealedValue(cd.seg, upto) {
			verified[cd.name] = true
			changed = true
			return
		}
		if name, ok := c.sealRewriteSegment(cd.sh, cd.seg); ok {
			res.Rewritten++
			delete(verified, cd.name)
			verified[name] = true
			changed = true
			return
		}
		res.Failed++
		pending = true
	}
	for _, list := range [][]sealCand{primary, carryOnly} {
		for _, cd := range list {
			if !budgetLeft() || c.maintStopping() {
				pending = true
				break
			}
			examine(cd, cd.seg.used)
		}
	}
	// Anything not examined is still owed; a carried copy skipped above is too.
	if res.Examined < len(primary)+len(carryOnly) {
		pending = true
	}

	// The active segment, last: once every sealed segment is clean, and within the same budget.
	if !pending {
		if !c.sealMigrateActive(budgetLeft, oldDict, examine) {
			pending = true
		}
	}

	if res.Rewritten > 0 {
		c.Reindex() // the rewritten segments need their sidecars rebuilt
		c.pruneDicts()
	}
	if !pending && c.sealMigrationComplete(verified, oldDict, prog.RetiredBelow) {
		c.pruneDicts()
		if !c.deleteDictsBelow(prog.RetiredBelow) && c.certifySealMigration(stamp, gen) {
			c.sealCleanGen.Store(int64(gen))
			_ = os.Remove(c.sealProgressPath()) //nolint:errcheck // a stale progress file names a policy the marker already certifies
			res.Done = true
			return res
		}
	}
	if changed {
		prog.Verified = c.liveVerified(verified)
		c.saveSealProgress(prog)
	}
	return res
}

// sealMigrateActive examines each shard's active segment once the sealed ones are clean. One that holds a
// clear value the policy seals, or is on an old dictionary, is retired from the write path -- the next
// append starts a fresh segment under the current codec -- and rewritten. One that is clean up to the
// extent read under the shard lock is left where it is: every record after that extent was encoded under
// the current policy. Reports whether every active segment was dealt with.
func (c *Collection) sealMigrateActive(budgetLeft func() bool, oldDict func(*segment) bool, examine func(sealCand, int)) bool {
	for i, sh := range c.shards {
		sh.mu.RLock()
		act := sh.act
		upto := 0
		if act != nil {
			upto = act.used
		}
		sh.mu.RUnlock()
		if act == nil || upto == 0 {
			continue
		}
		if !budgetLeft() || c.maintStopping() {
			return false
		}
		if !oldDict(act) && !c.segmentHasUnsealedValue(act, upto) {
			continue
		}
		// Durable first, so a deferred append in it is published by the sync that makes it so rather
		// than moved into the replacement unannounced.
		if err := c.syncAll(); err != nil {
			return false
		}
		sh.mu.Lock()
		if sh.act != act {
			sh.mu.Unlock()
			return false // it sealed meanwhile: the next pass takes it as a sealed segment
		}
		if act.persistent && act.synced != act.used {
			// An append landed after the sync. Retiring it now would leave that tail for a later
			// sync to flush from a segment the rewrite is about to unmap; the next pass retries.
			sh.mu.Unlock()
			return false
		}
		sh.act = nil
		used := act.used
		sh.mu.Unlock()
		examine(sealCand{sh: sh, seg: act, name: sealProgName(i, act), forced: true}, used)
	}
	return true
}

// sealMigrationComplete reports whether every segment of the store is verified clean under the
// migration's policy, needs no old dictionary and carries no copy of one. The active segment is not
// required to be verified: sealMigrateActive has just found it clean or replaced it.
func (c *Collection) sealMigrationComplete(verified map[string]bool, oldDict func(*segment) bool, retiredBelow uint32) bool {
	for i, sh := range c.shards {
		sh.mu.RLock()
		for _, seg := range sh.segs {
			if seg == nil || seg.used == 0 {
				continue
			}
			if oldDict(seg) || segCarriesDictBelow(seg, retiredBelow) ||
				(seg != sh.act && !verified[sealProgName(i, seg)]) {
				sh.mu.RUnlock()
				return false
			}
		}
		sh.mu.RUnlock()
	}
	return true
}

// sealRewriteSegment re-encodes src under the current policy and codec and swaps the result in through
// the staged rewrite merges use, returning the replacement's progress name.
//
// The reseal writes every record whole, so the staged output is columnarized before the commit, as a
// merge's is (rewrite_columnar.go), rather than handed to the seal-time worker: the worker would
// rewrite it a second time under a new file name, which the progress file has not verified, so the
// next pass would read it back again. The columns are built from the resealed records, in which every
// value the policy names is sealed, and a sealed value never enters a column or a remnant dictionary.
func (c *Collection) sealRewriteSegment(sh *shard, src *segment) (string, bool) {
	out := c.resealSegmentsAs(sh, []*segment{src}, c.currentCodec(), mergeTmpPrefix)
	if out == nil {
		return "", false
	}
	out = c.columnarizeStaged(sh, out)
	if !c.commitSegmentRewrite(sh, []*segment{src}, out, nil, func() { sh.replaceQueuedSealLocked(src, out) }) {
		return "", false
	}
	if out.columnarized() {
		c.persistColumnarizedSidecar(sh, out)
	}
	return c.sealProgNameIn(sh, out), true
}

// sealProgNameIn is sealProgName for a segment of sh.
func (c *Collection) sealProgNameIn(sh *shard, seg *segment) string {
	for i, s := range c.shards {
		if s == sh {
			return sealProgName(i, seg)
		}
	}
	return ""
}

// sealRewriteStamp is what a rewrite that re-encodes every record (a merge, a retention trim) captures
// before it starts, so that afterwards it can tell whether its output was written under one policy
// throughout. See noteSealVerifiedRewrite.
type sealRewriteStamp struct {
	stamp string
	gen   uint64
	ok    bool
}

// captureSealRewrite records the policy a rewrite is about to encode under. Caller holds maintMu.
func (c *Collection) captureSealRewrite() sealRewriteStamp {
	if !c.SealsValues() || c.dir == "" || !c.appendOnly() {
		return sealRewriteStamp{}
	}
	// gen before the stamp: SetEncryptedAttrs installs the set and then bumps gen, so a widen that
	// lands between the two reads changes gen by the time noteSealVerifiedRewrite reads it again.
	gen := c.sealGen.Load()
	return sealRewriteStamp{stamp: c.sealMigrationStamp(), gen: gen, ok: true}
}

// noteSealVerifiedRewrite records out, the committed output of a rewrite that re-encoded every record
// of its sources, as verified in a seal migration in progress, so the migration does not read it back.
// A rewrite seals as it encodes, so its output is clean under the policy it was written under, PROVIDED
// that policy held for the whole build and is the one the migration establishes, and the output is not
// compressed under a dictionary the migration is retiring:
//
//   - the stamp captured before the build must equal the migration's stamp and the current one, and
//     the widening generation must not have moved. A widen landing mid-build would leave records
//     encoded before it unsealed under the new set; comparing the stamp alone would miss a narrowing
//     followed by a widen back (records written in between hold the value in the clear), and the
//     generation catches that, since the widen back bumps it.
//   - no progress file, or one for another policy, records nothing: the migration has not started, or
//     its first pass will discard the list anyway.
//
// The progress file is replaced atomically, after the commit, so a crash in between costs one more
// read of the output. Caller holds maintMu, which every pass that writes the file also holds.
func (c *Collection) noteSealVerifiedRewrite(sh *shard, out *segment, before sealRewriteStamp) bool {
	if !before.ok || out == nil {
		return false
	}
	if c.sealGen.Load() != before.gen || c.sealMigrationStamp() != before.stamp {
		return false
	}
	prog := c.loadSealProgress()
	if prog == nil || prog.Stamp != before.stamp {
		return false
	}
	if id, ok := c.dicts.idFor(out.codec); !ok || (id != 0 && id < prog.RetiredBelow) {
		return false
	}
	sh.mu.RLock()
	carries := segCarriesDictBelow(out, prog.RetiredBelow)
	sh.mu.RUnlock()
	if carries {
		return false
	}
	name := c.sealProgNameIn(sh, out)
	if name == "" {
		return false
	}
	verified := make(map[string]bool, len(prog.Verified)+1)
	for _, n := range prog.Verified {
		verified[n] = true
	}
	verified[name] = true
	prog.Verified = c.liveVerified(verified)
	c.saveSealProgress(prog)
	return true
}

// sealProgName names a segment in the progress file: its shard and its file. A RAM segment has no file
// and is never verified, which only matters to a store with no directory, and such a store never gets here.
func sealProgName(shard int, seg *segment) string {
	return fmt.Sprintf("%d/%s", shard, filepath.Base(seg.path))
}

// liveVerified returns the verified names that still name a segment, so the file does not keep names
// retention or a merge has since removed.
func (c *Collection) liveVerified(verified map[string]bool) []string {
	var out []string
	for i, sh := range c.shards {
		sh.mu.RLock()
		for _, seg := range sh.segs {
			if seg == nil {
				continue
			}
			if n := sealProgName(i, seg); verified[n] {
				out = append(out, n)
			}
		}
		sh.mu.RUnlock()
	}
	return out
}

func (c *Collection) sealProgressPath() string { return filepath.Join(c.dir, sealProgressFile) }

// loadSealProgress returns the persisted progress, or nil if there is none or it cannot be read -- which
// starts the migration over: a rescan, never a skipped segment.
func (c *Collection) loadSealProgress() *sealProgress {
	data, err := os.ReadFile(c.sealProgressPath())
	if err != nil {
		return nil
	}
	var p sealProgress
	if json.Unmarshal(data, &p) != nil || p.Version != sealProgressVersion || p.Stamp == "" {
		return nil
	}
	return &p
}

// saveSealProgress replaces the progress file atomically. A failure costs a rescan of what this pass
// verified, so it is not reported.
func (c *Collection) saveSealProgress(p *sealProgress) {
	data, err := json.Marshal(p)
	if err != nil {
		return
	}
	_ = writeFileDurable(c.sealProgressPath(), data) //nolint:errcheck // best effort, see above
}
