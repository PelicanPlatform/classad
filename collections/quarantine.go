package collections

// Setting whole segment files of a closed store aside, and putting them back.
//
// The caller decides which segments go -- ScanSegments shows it what each file holds, in its
// own terms -- and QuarantineSegments only checks that what it is asked to move is a segment
// the store can lose without breaking, then moves it under quarantine/, where Open does not
// look (it reads shard directories by number) and Fsck does not either. Nothing is deleted:
// RestoreQuarantined, or moving each file back by hand, undoes it.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrWriteTarget is returned when a segment asked to be quarantined is the one Open would make
// its shard's write target.
var ErrWriteTarget = errors.New("collections: segment is its shard's write target")

// QuarantineOptions controls a QuarantineSegments or RestoreQuarantined pass.
type QuarantineOptions struct {
	// DryRun checks everything and reports what would move, and writes nothing.
	DryRun bool
}

// QuarantineMove is one file moved, or to be moved in a dry run.
type QuarantineMove struct {
	From, To string
}

// QuarantinedSegment is one segment file moved, with its sidecars.
type QuarantinedSegment struct {
	// From and To are the segment file before and after the move.
	From, To string
	// Moves lists every file moved, the segment first and then whichever of its .idx and .kidx
	// sidecars exist, with exact paths. Renaming each To back to its From undoes the move.
	Moves []QuarantineMove
}

// QuarantineReport is the outcome of a QuarantineSegments or RestoreQuarantined pass.
type QuarantineReport struct {
	Dir     string
	DryRun  bool
	Restore bool // the moves are out of quarantine/ rather than into it
	// Dictionaries are the dictionary files a restore moved back from dicts/attic/ into dicts/
	// (or would), before any segment: Open retires a dictionary there when no segment in a
	// shard directory names it, which is the case while its segments are under quarantine/.
	Dictionaries []QuarantineMove
	// Segments are the segments moved, or that would move, in the order given.
	Segments []QuarantinedSegment
	// DroppedSnapshots are the shard directory snapshots removed (or that would be). A snapshot
	// describes the segment set it was written over; the next open rebuilds it.
	DroppedSnapshots []string
}

// String renders the report for an operator.
func (r *QuarantineReport) String() string {
	var b strings.Builder
	what := "quarantine"
	if r.Restore {
		what = "restore"
	}
	if r.DryRun {
		what += " (dry run)"
	}
	verb := "moved"
	if r.DryRun {
		verb = "would move"
	}
	fmt.Fprintf(&b, "%s %s: %d segment(s)\n", what, r.Dir, len(r.Segments))
	for _, mv := range r.Dictionaries {
		fmt.Fprintf(&b, "  %s %s -> %s\n", verb, mv.From, mv.To)
	}
	for _, s := range r.Segments {
		for _, mv := range s.Moves {
			fmt.Fprintf(&b, "  %s %s -> %s\n", verb, mv.From, mv.To)
		}
	}
	for _, p := range r.DroppedSnapshots {
		fmt.Fprintf(&b, "  dropped %s (rebuilt on the next open)\n", p)
	}
	return b.String()
}

// segmentSidecarSuffixes are the derived files that belong to one segment file and move with it.
var segmentSidecarSuffixes = []string{".idx", ".kidx"}

// QuarantineSegments moves the given segment files of the closed store at dir, each with its
// .idx and .kidx sidecars, into quarantine/<shard>/ under dir, and removes the directory
// snapshot of every shard it touched. The store then opens without them. Nothing is deleted:
// the report lists every file's exact source and destination, and RestoreQuarantined (or
// renaming each back) undoes the move.
//
// It is meant for append-only stores (an Archive), where every record stands alone. On a keyed
// store, writing a key's newer version marks its older versions superseded on disk, so
// quarantining a segment that holds a key's newest version can leave the key reading as
// deleted: the older versions are still there but are not served. A segment whose records are
// all current elsewhere as well, such as a recovered copy of another segment, can be set aside
// from either kind. Nothing in a store directory records which kind it is, so this is not
// checked.
//
// It decides nothing about what the records are; it moves exactly the files named. Each path
// (absolute, or relative to the working directory, as SegmentInfo.Path gives it) must be a
// segment data file Open loads -- seg-<n>.d<dict>.dat directly inside a numbered shard
// directory of dir -- and is refused otherwise: a path outside the store, a sidecar, a
// snapshot, a marker, a symlink, a file under quarantine/, a path named twice. It also refuses:
//
//   - while a touched shard holds the marker of an interrupted segment rewrite or a retire note
//     (ErrPendingRecovery): Open finishes either first, which changes the segment set;
//   - the segment Open would make the shard's write target (ErrWriteTarget): the last in the
//     order recovery loads segments in, by the commit sequence of each one's first record, an
//     empty segment last and the file number breaking ties. Open does not append to that
//     segment when it is interned or its dictionary did not verify, but it is refused all the
//     same. A segment file that will not map is never the write target (Open fails on it);
//   - a destination, or a .idx or .kidx beside it, that already exists under quarantine/;
//   - a shard directory, quarantine/ or quarantine/<shard>/ that is a symlink (or not a
//     directory): a rename would follow it, possibly into a shard directory Open loads.
//
// Every check is made before anything moves, so a refusal moves nothing and returns no
// report. An error after the first move returns the report of what moved with it. After the
// moves the destination and source directories are fsynced.
//
// The store must be closed, and nothing here can check that: the package takes no lock on a
// store directory. A caller that shares the directory with a daemon must hold whatever lock
// that daemon takes. DryRun makes every check and moves nothing.
func QuarantineSegments(dir string, segments []string, opts QuarantineOptions) (*QuarantineReport, error) {
	if !mmapSupported {
		return nil, errNoMmap
	}
	absDir, err := resolveDir(dir)
	if err != nil {
		return nil, fmt.Errorf("quarantine: %w", err)
	}
	shardDirs, err := numberedShardDirs(absDir)
	if err != nil {
		return nil, err
	}
	isShard := make(map[string]bool, len(shardDirs))
	for _, sd := range shardDirs {
		isShard[sd] = true
	}

	var cands []quarantineCand
	seen := map[string]bool{}
	touched := map[string]bool{}
	for _, p := range segments {
		abs, absErr := resolveParent(p)
		if absErr != nil {
			return nil, fmt.Errorf("quarantine: %w", absErr)
		}
		shardDir, name := filepath.Dir(abs), filepath.Base(abs)
		if !isShard[shardDir] {
			return nil, fmt.Errorf("quarantine: %s is not inside a shard directory of %s", p, dir)
		}
		if _, ok := parseSegFileName(name); !ok {
			return nil, fmt.Errorf("quarantine: %s is not a segment data file (seg-<n>.d<dict>.dat)", p)
		}
		st, lerr := os.Lstat(abs)
		if lerr != nil {
			return nil, fmt.Errorf("quarantine: %w", lerr)
		}
		if !st.Mode().IsRegular() {
			return nil, fmt.Errorf("quarantine: %s is not a regular file", p)
		}
		if seen[abs] {
			return nil, fmt.Errorf("quarantine: %s is named twice", p)
		}
		seen[abs] = true
		touched[shardDir] = true
		cands = append(cands, quarantineCand{shardDir: shardDir, name: name})
	}
	if len(cands) == 0 {
		return &QuarantineReport{Dir: absDir, DryRun: opts.DryRun}, nil
	}
	for _, shardDir := range sortedShardDirs(touched) {
		target, ok, terr := shardWriteTarget(shardDir)
		if terr != nil {
			return nil, terr
		}
		if ok && seen[filepath.Join(shardDir, target)] {
			return nil, fmt.Errorf("%w: %s (Open appends to it)", ErrWriteTarget, filepath.Join(shardDir, target))
		}
	}
	if cerr := checkQuarantineTargets(absDir, cands); cerr != nil {
		return nil, cerr
	}
	r := &QuarantineReport{Dir: absDir, DryRun: opts.DryRun}
	r.Segments, r.DroppedSnapshots, err = quarantineFiles(absDir, cands, opts.DryRun)
	return r, err
}

// RestoreQuarantined moves segment files set aside under quarantine/ back into their shard
// directories of the closed store at dir, with whichever of their sidecars were moved with
// them, and removes the directory snapshot of every shard it touched. It is the inverse of
// QuarantineSegments, and of the moves QuarantineDictless and Repair make.
//
// Each path must be a segment data file directly inside quarantine/<shard>/ of dir, for a
// numbered shard directory that exists. It refuses while a touched shard holds an interrupted
// segment rewrite or a retire note (ErrPendingRecovery), and refuses a segment whose shard already holds a
// segment with the same file number -- the store has reissued the number since, and a shard
// cannot hold two -- or whose destination, or a sidecar's, exists. quarantine/, quarantine/<n>/
// and the shard directory must each be a directory, not a symlink.
//
// A dictionary a restored segment names that dicts/ no longer holds -- Open retires one to
// dicts/attic/ once no segment in a shard directory names it, as happens while its segments
// are under quarantine/ -- is moved back from dicts/attic/ first, and reported in
// Dictionaries. One that is in neither, and of which no segment Open will load after the
// restore carries a copy in its trailer, is refused. Every check is made before
// anything moves; an error after the first move returns the report of what moved with it. The
// store must be closed, as for QuarantineSegments.
func RestoreQuarantined(dir string, quarantined []string, opts QuarantineOptions) (*QuarantineReport, error) {
	absDir, err := resolveDir(dir)
	if err != nil {
		return nil, fmt.Errorf("restore: %w", err)
	}
	shardDirs, err := numberedShardDirs(absDir)
	if err != nil {
		return nil, err
	}
	isShard := make(map[string]bool, len(shardDirs))
	for _, sd := range shardDirs {
		isShard[sd] = true
	}
	qroot := filepath.Join(absDir, quarantineDir)
	type restore struct {
		from, to string
		num      uint64
		dictID   uint32
	}
	var restores []restore
	seen := map[string]bool{}
	touched := map[string]bool{}
	for _, p := range quarantined {
		abs, absErr := resolveParent(p)
		if absErr != nil {
			return nil, fmt.Errorf("restore: %w", absErr)
		}
		qdir, name := filepath.Dir(abs), filepath.Base(abs)
		if filepath.Dir(qdir) != qroot {
			return nil, fmt.Errorf("restore: %s is not inside %s/<shard>/", p, qroot)
		}
		shardDir := filepath.Join(absDir, filepath.Base(qdir))
		if !isShard[shardDir] {
			return nil, fmt.Errorf("restore: %s has no shard directory %s to go back to", p, shardDir)
		}
		sf, ok := parseSegFileName(name)
		if !ok {
			return nil, fmt.Errorf("restore: %s is not a segment data file (seg-<n>.d<dict>.dat)", p)
		}
		st, lerr := os.Lstat(abs)
		if lerr != nil {
			return nil, fmt.Errorf("restore: %w", lerr)
		}
		if !st.Mode().IsRegular() {
			return nil, fmt.Errorf("restore: %s is not a regular file", p)
		}
		if seen[abs] {
			return nil, fmt.Errorf("restore: %s is named twice", p)
		}
		seen[abs] = true
		touched[shardDir] = true
		restores = append(restores, restore{from: abs, to: filepath.Join(shardDir, name), num: sf.num, dictID: sf.dictID})
	}
	r := &QuarantineReport{Dir: absDir, DryRun: opts.DryRun, Restore: true}
	if len(restores) == 0 {
		return r, nil
	}
	// A rename follows a symlinked directory wherever it points.
	realDirs := []string{qroot}
	for _, rs := range restores {
		realDirs = append(realDirs, filepath.Dir(rs.from), filepath.Dir(rs.to))
	}
	for _, d := range realDirs {
		if derr := checkRealDir(d, false); derr != nil {
			return nil, fmt.Errorf("restore: %w", derr)
		}
	}
	nums := map[string]map[uint64]string{}
	for _, shardDir := range sortedShardDirs(touched) {
		files, lerr := shardSegFiles(shardDir)
		if lerr != nil {
			return nil, lerr
		}
		nums[shardDir] = map[uint64]string{}
		for _, sf := range files {
			nums[shardDir][sf.num] = sf.name
		}
	}
	for _, rs := range restores {
		shardDir := filepath.Dir(rs.to)
		if have, dup := nums[shardDir][rs.num]; dup {
			return nil, fmt.Errorf("restore: %s holds %s, with the same file number as %s",
				shardDir, have, filepath.Base(rs.from))
		}
		nums[shardDir][rs.num] = filepath.Base(rs.from)
		if ferr := checkMoveTargetsFree(rs.from, rs.to); ferr != nil {
			return nil, ferr
		}
	}
	dictUsers := map[uint32]string{}
	var restoring []string
	for _, rs := range restores {
		dictUsers[rs.dictID] = rs.from
		restoring = append(restoring, rs.from)
	}
	dictMoves, err := restoreDictMoves(absDir, len(shardDirs), dictUsers, restoring)
	if err != nil {
		return nil, err
	}
	// The dictionaries go back first: one in dicts/ with its segments still under quarantine/ is
	// retired again by the next open, while a segment back without its dictionary stops Open.
	for _, mv := range dictMoves {
		if !opts.DryRun {
			if _, lerr := os.Lstat(mv.To); lerr == nil {
				return r, fmt.Errorf("restore: %s already exists; not moving %s over it", mv.To, mv.From)
			}
			if rerr := os.Rename(mv.From, mv.To); rerr != nil {
				return r, fmt.Errorf("restore: moving %s: %w", mv.From, rerr)
			}
		}
		r.Dictionaries = append(r.Dictionaries, mv)
	}
	if len(dictMoves) > 0 && !opts.DryRun {
		dictsDir := filepath.Join(absDir, "dicts")
		if serr := syncDirs([]string{dictsDir, filepath.Join(dictsDir, "attic")}); serr != nil {
			return r, fmt.Errorf("restore: %w", serr)
		}
	}
	var dirs []string
	var moveErr error
	for _, rs := range restores {
		seg := QuarantinedSegment{From: rs.from, To: rs.to}
		moves, merr := moveSegmentFiles(rs.from, rs.to, opts.DryRun)
		seg.Moves = moves
		if len(moves) > 0 {
			r.Segments = append(r.Segments, seg)
			dirs = append(dirs, filepath.Dir(rs.from))
		}
		if merr != nil {
			moveErr = fmt.Errorf("restore: %w", merr)
			break
		}
	}
	// Dropped for every touched shard, even when a move failed: see quarantineFiles.
	r.DroppedSnapshots, err = dropShardSnapshots(sortedShardDirs(touched), opts.DryRun)
	if opts.DryRun {
		return r, errors.Join(moveErr, err)
	}
	return r, errors.Join(moveErr, err, syncDirs(append(sortedShardDirs(touched), dirs...)))
}

// restoreDictMoves plans the dictionary files a restore needs back. users maps each dictionary
// id the restored segments name to one of those segments (for the error); restoring lists them
// all. A non-zero id dicts/ does not hold is moved back from dicts/attic/ when it is there. One
// that is in neither is refused unless a copy rides in the trailer of a segment file Open will
// load after the restore -- one in a shard directory, or one being restored -- which Open
// writes back to dicts/ itself (restoreDictsFromSegments).
func restoreDictMoves(dir string, shards int, users map[uint32]string, restoring []string) ([]QuarantineMove, error) {
	dictsDir := filepath.Join(dir, "dicts")
	atticDir := filepath.Join(dictsDir, "attic")
	ids := map[uint32]bool{}
	for id := range users {
		ids[id] = true
	}
	var moves []QuarantineMove
	want := map[uint32]bool{}
	for _, id := range sortedDictIDs(ids) {
		if id == 0 { // the base codec comes from Options, never a file
			continue
		}
		name := fmt.Sprintf("%d.zst", id)
		_, err := os.Lstat(filepath.Join(dictsDir, name))
		if err == nil {
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("restore: %w", err)
		}
		if st, aerr := os.Lstat(filepath.Join(atticDir, name)); aerr == nil && st.Mode().IsRegular() {
			moves = append(moves, QuarantineMove{From: filepath.Join(atticDir, name), To: filepath.Join(dictsDir, name)})
			continue
		}
		want[id] = true
	}
	if len(want) == 0 {
		return moves, nil
	}
	found := sweepDictReplicas(dir, shards, want)
	for _, p := range restoring {
		tr, ok := readSegTrailerFile(p)
		if !ok {
			continue
		}
		for id := range want {
			if _, have := found[id]; have {
				continue
			}
			if d, has := tr.dictReplica(id); has && usableDictReplica(d, id) {
				found[id] = foundReplica{from: p}
			}
		}
	}
	for _, id := range sortedDictIDs(want) {
		if _, ok := found[id]; !ok {
			return nil, fmt.Errorf("restore: %s names dictionary %d, which is in neither %s nor %s, and no segment carries a copy",
				users[id], id, dictsDir, atticDir)
		}
	}
	return moves, nil
}

// quarantineCand is a segment file to move into quarantine/: its shard directory and name.
type quarantineCand struct {
	shardDir string
	name     string
}

// checkQuarantineTargets makes, for every candidate before any moves, the checks the moves of
// quarantineFiles depend on: each source shard directory is a directory and not a symlink, as
// are quarantine/ and quarantine/<shard>/ where they exist (a rename follows a symlinked
// directory wherever it points, a shard directory Open loads included), and no destination of
// a segment file or of either sidecar exists.
func checkQuarantineTargets(dir string, cands []quarantineCand) error {
	if err := checkRealDir(filepath.Join(dir, quarantineDir), true); err != nil {
		return err
	}
	for _, c := range cands {
		qdir := filepath.Join(dir, quarantineDir, filepath.Base(c.shardDir))
		if err := checkRealDir(c.shardDir, false); err != nil {
			return err
		}
		if err := checkRealDir(qdir, true); err != nil {
			return err
		}
		if err := checkMoveTargetsFree(filepath.Join(c.shardDir, c.name), filepath.Join(qdir, c.name)); err != nil {
			return err
		}
	}
	return nil
}

// checkRealDir refuses p unless it is a directory and not a symlink to one. With mayBeAbsent a
// p that does not exist passes.
func checkRealDir(p string, mayBeAbsent bool) error {
	st, err := os.Lstat(p)
	if mayBeAbsent && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("collections: %s is a symlink; it must be a directory", p)
	}
	if !st.IsDir() {
		return fmt.Errorf("collections: %s is not a directory", p)
	}
	return nil
}

// quarantineFiles moves each candidate segment file, and whichever of its sidecars exist, to
// quarantine/<shard>/ under dir, then drops the directory snapshot of every shard touched and
// fsyncs the directories involved. With dryRun it reports the same moves and makes none. On an
// error it returns what it had moved so far. The caller runs checkQuarantineTargets first.
func quarantineFiles(dir string, cands []quarantineCand, dryRun bool) ([]QuarantinedSegment, []string, error) {
	var out []QuarantinedSegment
	touched := map[string]bool{}
	qdirs := map[string]bool{}
	var moveErr error
	for _, c := range cands {
		qdir := filepath.Join(dir, quarantineDir, filepath.Base(c.shardDir))
		src, dst := filepath.Join(c.shardDir, c.name), filepath.Join(qdir, c.name)
		if !dryRun {
			if err := os.MkdirAll(qdir, 0o755); err != nil {
				moveErr = fmt.Errorf("quarantine: %w", err)
				break
			}
			if err := checkRealDir(qdir, false); err != nil {
				moveErr = fmt.Errorf("quarantine: %w", err)
				break
			}
			qdirs[qdir] = true
		}
		moves, err := moveSegmentFiles(src, dst, dryRun)
		if len(moves) > 0 {
			out = append(out, QuarantinedSegment{From: src, To: dst, Moves: moves})
			touched[c.shardDir] = true
		}
		if err != nil {
			moveErr = fmt.Errorf("quarantine: %w", err)
			break
		}
	}
	// A directory snapshot names record offsets inside segments that are no longer in the
	// shard. It is a cache that rebuilds on the next open, and a stale one turns a readable
	// store into a wrong one -- the same rule Repair follows. So it goes for every shard a
	// segment left, even when a later move failed.
	dropped, err := dropShardSnapshots(sortedShardDirs(touched), dryRun)
	if dryRun {
		return out, dropped, errors.Join(moveErr, err)
	}
	// The new entries first, then the removals: quarantine/<shard>/, quarantine/ and the store
	// root (either may have just been created), then each source shard.
	sync := sortedShardDirs(qdirs)
	if len(qdirs) > 0 {
		sync = append(sync, filepath.Join(dir, quarantineDir), dir)
	}
	sync = append(sync, sortedShardDirs(touched)...)
	return out, dropped, errors.Join(moveErr, err, syncDirs(sync))
}

// sidecarRenameFailHook is a test seam: when non-nil and it returns a non-nil error for a
// sidecar's path, moveSegmentFiles fails that sidecar's rename with the error instead of making
// it, as a failure after the segment file itself has moved. Nil in production.
var sidecarRenameFailHook func(path string) error

// moveSegmentFiles renames a segment file from src to dst, then each of its sidecars that
// exists. With dryRun it lists the same moves and renames nothing. A sidecar that does not
// exist is not an error; one that exists and will not move is, and so is a destination that
// exists.
func moveSegmentFiles(src, dst string, dryRun bool) ([]QuarantineMove, error) {
	var moves []QuarantineMove
	if dryRun {
		if _, err := os.Lstat(src); err != nil {
			return nil, err
		}
		moves = append(moves, QuarantineMove{From: src, To: dst})
		for _, suffix := range segmentSidecarSuffixes {
			if _, err := os.Lstat(src + suffix); err == nil {
				moves = append(moves, QuarantineMove{From: src + suffix, To: dst + suffix})
			}
		}
		return moves, nil
	}
	// A rename replaces what is at its destination; nothing here may delete anything.
	if err := checkMoveTargetsFree(src, dst); err != nil {
		return nil, err
	}
	if err := os.Rename(src, dst); err != nil {
		return nil, fmt.Errorf("moving %s: %w", src, err)
	}
	moves = append(moves, QuarantineMove{From: src, To: dst})
	for _, suffix := range segmentSidecarSuffixes {
		var err error
		if sidecarRenameFailHook != nil {
			err = sidecarRenameFailHook(src + suffix)
		}
		if err == nil {
			err = os.Rename(src+suffix, dst+suffix)
		}
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return moves, fmt.Errorf("moving %s: %w", src+suffix, err)
		}
		moves = append(moves, QuarantineMove{From: src + suffix, To: dst + suffix})
	}
	return moves, nil
}

// checkMoveTargetsFree refuses a move of src (a segment file) to dst when dst, or dst's .idx
// or .kidx, already exists. A sidecar there would be replaced by src's, or, when src has none,
// would be taken for the moved segment's own: it describes some other file's records.
func checkMoveTargetsFree(src, dst string) error {
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("collections: %s already exists; not moving %s over it", dst, src)
	}
	for _, suffix := range segmentSidecarSuffixes {
		if _, err := os.Lstat(dst + suffix); err == nil {
			return fmt.Errorf("collections: %s already exists; not moving %s to %s beside it", dst+suffix, src, dst)
		}
	}
	return nil
}

// dropShardSnapshots removes the directory snapshot of each shard directory, returning the
// ones removed (with dryRun, the ones that exist).
func dropShardSnapshots(shardDirs []string, dryRun bool) ([]string, error) {
	var dropped []string
	for _, shardDir := range shardDirs {
		snap := filepath.Join(shardDir, dirSnapName)
		if dryRun {
			if _, err := os.Stat(snap); err == nil {
				dropped = append(dropped, snap)
			}
			continue
		}
		err := os.Remove(snap)
		if err == nil {
			dropped = append(dropped, snap)
			continue
		}
		if !os.IsNotExist(err) {
			return dropped, fmt.Errorf("dropping %s: %w", snap, err)
		}
	}
	return dropped, nil
}

func syncDirs(dirs []string) error {
	done := map[string]bool{}
	for _, d := range dirs {
		if done[d] {
			continue
		}
		done[d] = true
		if err := syncDir(d); err != nil {
			return fmt.Errorf("fsync %s: %w", d, err)
		}
	}
	return nil
}

// shardWriteTarget names the segment file of a closed shard that Open would make its write
// target: the last in recovery's order (segOrderKey). Each file is mapped read-only and its
// ordering key read exactly as recovery reads it -- past a first record its sidecar records as
// damaged, and nothing at all for an empty segment. A file that will not map is left out: Open
// cannot load it, so it is not the target. ok is false when no file maps. A shard with an
// interrupted rewrite or a retire note is refused (ErrPendingRecovery), as shardSegFiles refuses it.
func shardWriteTarget(shardDir string) (name string, ok bool, err error) {
	files, err := shardSegFiles(shardDir)
	if err != nil {
		return "", false, err
	}
	// The mapping needs a collection for its dictionary registry and hasher only; no record is
	// decoded, so the registry stays empty and every segment maps with the identity codec.
	c := New(Options{Shards: 1})
	var best segOrderKey
	for _, sf := range files {
		m := c.mapSegmentFileMode(shardDir, sf, 0, true)
		if m.err != nil {
			continue
		}
		_ = m.seg.unmapAndHook() //nolint:errcheck // a read-only mapping: there is nothing to flush
		k := segOrderKey{firstSeq: m.firstSeq, hasSeq: m.hasSeq, num: sf.num}
		if !ok || best.less(k) {
			best, name, ok = k, sf.name, true
		}
	}
	return name, ok, nil
}

// resolveDir returns dir as an absolute path with every symlink resolved, so paths given
// through different routes to the same directory compare equal. dir must be a directory.
func resolveDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", fmt.Errorf("%s is not a directory", dir)
	}
	return resolved, nil
}

// resolveParent returns p as an absolute path whose directory has every symlink resolved. The
// last element is left as it is, so a symlink there is seen as one.
func resolveParent(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(abs)), nil
}
