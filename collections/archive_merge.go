package collections

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// Segment merging for append-only (archive) collections.
//
// An archive's segment count grows without bound, and every sealed segment costs a mapping
// at open (loadShard mmaps them all, and each queried sidecar adds a second). Against a
// default vm.max_map_count of 65530 that is a ceiling of roughly 30k segments -- ~240 GiB at
// 8 MiB segments -- and it is a fail-to-START, not a slow query. Merging cold segments is
// what keeps a large archive under it while leaving the recent tail finely divided, which is
// what keeps queries fast (the open segment is rescanned per query, so its size is a
// per-query cost).
//
// Durability. A merge replaces N files with one, which is not an atomic operation, so it is
// staged behind an intent marker:
//
//  1. build the merged segment under a "tmp-merge" name -- recovery parses only
//     "seg-N.dX.dat", so the staged file is invisible until it is renamed
//  2. fsync it, then write the marker naming the sources and the target, and fsync that
//  3. rename the target into place
//  4. unlink the sources
//  5. remove the marker
//
// A crash before (2) leaves an ignored temp file and untouched sources: the merge simply did
// not happen. A crash anywhere after it leaves the marker, and recovery finishes the same
// steps -- each of which is idempotent -- so the outcome never depends on where it stopped.
// The ordering matters: the target is made durable and named in the marker BEFORE any source
// is removed, so no window can lose records. The cost of that choice is that a crash can
// leave the target and its sources briefly coexisting, which recovery resolves by completing
// the merge rather than by trying to detect duplicates after the fact.

// mergedBytes accumulates the source bytes every completed merge has rewritten. Merging is
// the only maintenance that rewrites archive data, so this is what a byte budget for it has
// to be sized against.
var mergedBytes atomic.Int64

// MergedBytes reports the total source bytes rewritten by merges since this process started.
func MergedBytes() int64 { return mergedBytes.Load() }

const (
	mergeTmpPrefix    = "tmp-merge"
	mergeMarkerSuffix = ".merging"
)

// mergeSegments replaces an adjacent run of sealed segments with a single segment holding
// all of their records, in order. run must be in append order and must not include the
// active segment. Reports whether the merge happened; a failure leaves the sources in place.
//
// The caller holds maintMu (as compaction and reseal do), so merges never overlap each other
// or a reseal.
func (c *Collection) mergeSegments(sh *shard, run []*segment) bool {
	if len(run) < 2 || sh.allocNamed == nil || sh.segDir == "" {
		return false
	}
	for _, s := range run {
		if s == nil || s.used == 0 {
			return false
		}
	}

	// Stage the merged segment under a name recovery ignores. Columnar sources whose layouts agree
	// are merged by concatenating their payloads (archive_colmerge.go); anything else is rewritten
	// record by record.
	sealCap := c.captureSealRewrite()
	merged := c.concatColumnarRun(sh, run, sealCap)
	if seams := c.colMergeSeams.Load(); merged != nil && seams != nil && seams.staged != nil && !seams.staged(merged) {
		merged.retire()
		merged.reapAndHook() //nolint:errcheck // best effort: the staged file is not part of the shard
		return false
	}
	if merged == nil {
		merged = c.resealSegmentsAs(sh, run, c.currentCodec(), mergeTmpPrefix)
		if merged == nil {
			return false
		}
		// The reseal writes every record whole; columnarize the output before it is published, so a
		// merge of columnar segments is columnar too (rewrite_columnar.go).
		merged = c.columnarizeStaged(sh, merged)
	}
	var moved int64
	for _, s := range run {
		moved += int64(s.used)
	}
	mergedBytes.Add(moved)
	if !c.commitSegmentRewrite(sh, run, merged, nil, nil) {
		return false
	}
	if merged.columnarized() {
		c.persistColumnarizedSidecar(sh, merged)
	}
	// Written under the current policy: a seal migration in progress need not read it back.
	c.noteSealVerifiedRewrite(sh, merged, sealCap)
	return true
}

// commitSegmentRewrite makes a rewritten segment durable and swaps it in for its sources.
//
// Shared by every operation that replaces sealed segments with one new file -- merging a run, and
// columnarizing one in place -- because the hard part is not the rewrite, it is being crash-safe
// about the swap. out must already have been staged under mergeTmpPrefix (so recovery ignores it
// until it is named) and srcs must be in append order with srcs[0] donating the id and slot.
//
// The sequence is: fsync the output, record the intent in a marker naming every source, rename the
// output into place, publish it, then unlink the sources. A crash at any point leaves a state
// finishPendingMerges can complete or discard, and it needs to know nothing about which rewrite
// produced the file.
//
// Reports whether the swap happened; on any failure the sources stay in place, since every caller
// is maintenance rather than a correctness dependency.
// reconcile, when non-nil, runs under the shard lock immediately before the swap is published, with
// the sources still in place. It exists for a rewrite whose sources can change AFTER the build read
// them: a sealed segment in a MUTABLE table can still be superseded in place, and the output was
// built off-lock, so a delete that landed mid-build would otherwise be dropped and the record would
// come back to life. Nil for a rewrite whose sources are immutable.
//
// postSwap, when non-nil, runs under the same shard lock immediately AFTER out replaces srcs[0] in
// sh.segs (so out.id is set and out is the segment findCurrent/lookupSealed reach). It exists for a
// rewrite that moves records to new offsets: by-key resolution (the directory and the sealed key
// index) must be reconciled to those new offsets in the SAME critical section as the swap, so out is
// never visible with a stale directory or an absent key index. Nil for a rewrite that does not move
// offsets under a directory (the append-only merge path has neither).
func (c *Collection) commitSegmentRewrite(sh *shard, srcs []*segment, out *segment, reconcile, postSwap func()) bool {
	abort := func() bool {
		out.retire()
		out.reapAndHook() //nolint:errcheck // best effort: the segment is already out of service, so a failed munmap or unlink leaks a file rather than corrupting one
		return false
	}
	if err := out.flush(); err != nil {
		return abort()
	}
	// The sources' records leave the shard, and crash recovery reads stamps against records, so
	// the durable horizon must cover them first (see horizon.go). A no-op for an append log.
	var need uint64
	for _, s := range srcs {
		need = max(need, s.maxSeq)
	}
	if !c.raiseHorizon(sh, need) {
		return abort()
	}

	// A source that has already left the shard is not ours to replace. Under maintMu, which every
	// caller holds, only a Truncate (which takes no maintMu) or a teardown removes one, and either
	// way the output must not be published. Checked here, before the marker exists, so the common
	// case leaves nothing on disk; checked again under the swap lock below for a removal that lands
	// in between.
	sh.mu.RLock()
	moved := rewriteSourcesMovedLocked(sh, srcs)
	sh.mu.RUnlock()
	if moved {
		return abort()
	}

	// Record the intent before removing anything, so a crash from here on is finishable.
	//
	// An in-memory shard skips this whole protocol, and not as a shortcut: the marker, the staged
	// name and the rename exist so a crash finds either the sources or the output and never half of
	// each. A RAM shard's segments do not outlive the process that would replay them, so there is no
	// torn state to recover from and nothing a marker could name. What remains is the swap below,
	// which is the part that is actually about the shard rather than about the filesystem -- and it
	// is identical either way, so the two backings converge on one rewrite instead of one backing
	// having no rewrite at all.
	marker := ""
	if sh.segDir != "" {
		marker = filepath.Join(sh.segDir, filepath.Base(out.path)+mergeMarkerSuffix)
		srcNames := make([]string, len(srcs))
		for i, s := range srcs {
			srcNames[i] = filepath.Base(s.path)
		}
		// The marker's name must be durable before the rename below: a crash that kept the
		// rename but not the marker would load the output beside its sources.
		if writeRetireFile(marker, []byte(strings.Join(srcNames, "\n"))) != nil || syncRetireDir(sh.segDir) != nil {
			_ = os.Remove(marker)
			return abort()
		}

		final := filepath.Join(sh.segDir, mergedFinalName(filepath.Base(out.path)))
		if err := os.Rename(out.path, final); err != nil {
			_ = os.Remove(marker)
			return abort()
		}
		out.path = final
	}

	// Publish before unlinking: a reader that already holds a source keeps its mapping alive
	// through the pin/reap path, so retiring the sources here is safe even mid-scan.
	sh.mu.Lock()
	if rewriteSourcesMovedLocked(sh, srcs) {
		// The source left the shard while the output was being staged (see the check above).
		// This used to leave the marker "for recovery to finish" -- and recovery did: it kept the
		// renamed output, under a file name of its own, so a Truncate that landed mid-rewrite had
		// the rewritten segment's records come back at the next open. Discard instead: the file
		// first, then the marker, so a crash between the two finds a marker with neither target
		// nor staged file and drops it without touching anything (finishPendingMerges).
		sh.mu.Unlock()
		abort() // unlinks out.path, which is the renamed output now
		if marker != "" {
			syncRetireDir(sh.segDir) //nolint:errcheck // best effort: the unlink should be durable before the marker goes
			_ = os.Remove(marker)
		}
		return false
	}
	if reconcile != nil {
		reconcile()
	}
	// A reseal that left superseded versions out reclaims them here, so the floor moves with
	// them: a transaction or paged read whose snapshot could see one must not trust a walk that
	// no longer finds it (see shard.gcFloor). The floor is the current sequence, not the dropped
	// versions' own stamps. A reseal rewrites only the segments holding an unsealed value, so it
	// can drop a chain's earlier delta and keep a later one in a segment it does not rewrite; a
	// snapshot that reads that later delta then finds a gap in its chain until the record that
	// collapsed the chain, which may be far above any dropped stamp. Finding that record means
	// walking each dropped key's chain; every dropped version was superseded at or below the
	// current sequence, and a reseal is a rare maintenance pass, so the cost of the coarse floor
	// is only refusing the paged reads and absent-key writes that began before it.
	if out.droppedVersions {
		sh.gcFloor = max(sh.gcFloor, sh.commitSeq)
	}
	out.id = srcs[0].id
	sh.segs[srcs[0].id] = out
	sh.segsChanged()
	if postSwap != nil {
		postSwap()
	}
	var toReap []*segment
	for i, s := range srcs {
		if i > 0 {
			sh.segs[s.id] = nil
			sh.segsChanged()
		}
		if s.retire() {
			toReap = append(toReap, s)
		}
	}
	sh.mu.Unlock()
	for _, s := range toReap {
		s.reapAndHook() //nolint:errcheck // munmap + unlink, off-lock
	}
	// A source still pinned by a reader is unlinked when its pins drain, which can be after the
	// process exits. The marker is what lets recovery finish the job, so it goes only once a
	// retire note names every source whose file is still on disk. If the note cannot be written
	// the marker stays: the output is named, so recovery unlinks the sources from it.
	if !sh.noteRetired(srcs) {
		return true
	}
	if marker != "" {
		// The rename and the sources' unlinks must be durable before the marker is gone: a crash
		// that kept its removal but not the rename would find the staged output unnamed and drop
		// it, with the sources already unlinked.
		if syncRetireDir(sh.segDir) == nil {
			_ = os.Remove(marker)
		}
	}
	return true
}

// rewriteSourcesMovedLocked reports whether srcs no longer occupy the slots a rewrite would replace:
// srcs[0] has left its slot, or one of them has become the write target. Either way the output
// must not be published. Caller holds sh.mu (read or write).
func rewriteSourcesMovedLocked(sh *shard, srcs []*segment) bool {
	if int(srcs[0].id) >= len(sh.segs) || sh.segs[srcs[0].id] != srcs[0] {
		return true
	}
	for _, s := range srcs {
		if s == sh.act {
			return true
		}
	}
	return false
}

// finishPendingMerges completes any merge interrupted by a crash. Called during recovery,
// before segments are loaded, so the shard is never assembled from a half-merged directory.
//
// Every step is idempotent: the rename is skipped if the target is already in place, and
// unlinking an absent source succeeds. A marker whose target is missing entirely (crashed
// between fsync and rename, with the temp file since removed) is dropped without touching
// the sources -- losing the merge is fine, losing records is not.
func finishPendingMerges(shardDir string) {
	entries, err := os.ReadDir(shardDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), mergeMarkerSuffix) {
			continue
		}
		marker := filepath.Join(shardDir, e.Name())
		body, err := os.ReadFile(marker)
		if err != nil {
			continue
		}
		staged := strings.TrimSuffix(e.Name(), mergeMarkerSuffix)
		final := mergedFinalName(staged)
		stagedPath := filepath.Join(shardDir, staged)
		finalPath := filepath.Join(shardDir, final)

		if _, err := os.Stat(finalPath); err != nil {
			if _, serr := os.Stat(stagedPath); serr != nil {
				// Neither target nor staged file survives: the merge never became durable.
				// Leave every source alone.
				_ = os.Remove(marker)
				continue
			}
			if err := os.Rename(stagedPath, finalPath); err != nil {
				continue // leave the marker; try again next open
			}
		}
		for _, name := range strings.Split(string(body), "\n") {
			name = strings.TrimSpace(name)
			if name == "" || name == final {
				continue
			}
			_ = os.Remove(filepath.Join(shardDir, name))
			_ = os.Remove(filepath.Join(shardDir, name+".idx"))
		}
		_ = os.Remove(marker)
	}
	// Drop any staged output with no marker: its merge never reached the durable point.
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), mergeTmpPrefix+"-") {
			if _, err := os.Stat(filepath.Join(shardDir, e.Name()+mergeMarkerSuffix)); err != nil {
				_ = os.Remove(filepath.Join(shardDir, e.Name()))
			}
		}
	}
}

// mergedFinalName maps a staged merge output ("tmp-merge-7.d0.dat") to the live segment name
// recovery will load ("seg-7.d0.dat"). Both the writer and the recovery path derive the
// target the same way, so a marker never has to record it.
func mergedFinalName(staged string) string {
	return "seg-" + strings.TrimPrefix(staged, mergeTmpPrefix+"-")
}
