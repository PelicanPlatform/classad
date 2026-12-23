package collections

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// Deferred unlinks that outlive the process.
//
// A segment that leaves the live set while a reader pins it is unlinked only when the last pin
// drops (segment.unpin). Until then its file is still a seg-N.dX.dat, which recovery loads as
// live. If the process exits first -- killed, or shut down while a scan, a snapshot window or a
// rewrite of its own still holds the pin -- the next open brings the retired records back: as a
// second copy of every record when the segment was rewritten, or as records that a retention
// pass or Truncate removed.
//
// So a retire whose unlink is deferred is written down: a note file in the shard directory naming
// the segment files to delete. The reap that unlinks the last of them removes the note, and
// recovery deletes every file a note names before it loads segments (finishPendingRetires). A
// file number is never reused while a note can still name it: numbers only grow within a process,
// and at open the allocator's counter is raised above every number a note that survives the open
// still names.

// retireNoteSuffix ends a note's file name. A note is named after the first segment it lists,
// which is retired exactly once, so two notes never share a name.
const retireNoteSuffix = ".retiring"

// retireNote is the in-memory side of one note file: how many of the files it names are still on
// disk, plus one hold for the writer until the note itself is durable. Whoever releases the last
// count removes the file. A file whose unlink failed is never released, so its note stays for the
// next open to finish.
type retireNote struct {
	path string
	left atomic.Int32
}

func (n *retireNote) release() {
	if n.left.Add(-1) == 0 {
		unlinkRetired(n.path) //nolint:errcheck // a note left behind names only retired files; the next open consumes it
	}
}

// settleRetireNote releases the segment's note once its reap has run. A file the reap failed to
// unlink keeps the note, so the next open retries the unlink.
func (s *segment) settleRetireNote() {
	s.reapMu.Lock()
	n := s.retireNote
	s.retireNote = nil
	s.reapMu.Unlock()
	if n == nil {
		return
	}
	if _, err := os.Lstat(s.path); err == nil {
		return
	}
	n.release()
}

// noteRetired makes the deletion of segs durable when any of their files is still on disk. segs
// have already been retired (segment.retire) and removed from the shard. Called off the shard
// lock, after the caller has reaped the segments no reader pins.
//
// A segment a reader still pins gets the note attached, and its eventual reap releases it. A
// segment already reaped is named only if its file survived the unlink; nothing releases that
// entry, so the note stays until the next open deletes the file.
//
// Reports false when the note could not be made durable. The caller then keeps whatever intent
// record it already has, so recovery can still finish the deletion.
func (sh *shard) noteRetired(segs []*segment) bool {
	if sh.segDir == "" {
		return true
	}
	n := &retireNote{}
	n.left.Store(1) // the writer's hold, released once the note is durable
	var names []string
	stuck := false // a file the reap already failed to unlink: the note outlives the process
	for _, s := range segs {
		if s == nil || !s.persistent || s.path == "" {
			continue
		}
		s.reapMu.Lock()
		if !s.reaped {
			s.retireNote = n
			n.left.Add(1)
			names = append(names, filepath.Base(s.path))
		} else if _, err := os.Lstat(s.path); err == nil {
			names = append(names, filepath.Base(s.path))
			stuck = true
		}
		s.reapMu.Unlock()
	}
	if len(names) == 0 {
		return true
	}
	n.path = filepath.Join(sh.segDir, names[0]+retireNoteSuffix)
	if retireNoteHook != nil {
		retireNoteHook(n.path)
	}
	if err := writeRetireFile(n.path, []byte(strings.Join(names, "\n"))); err != nil {
		_ = os.Remove(n.path)
		return false
	}
	// The note's name must be durable before anything it supersedes (a rewrite's marker) is
	// removed. A note left behind by a failed sync names only retired files, so it is harmless.
	if err := syncRetireDir(sh.segDir); err != nil {
		return false
	}
	if !stuck {
		n.release()
	}
	return true
}

// retireNoteHook is a test seam: when set, it runs just before a note is written, with the note's
// path. Nil in production.
var retireNoteHook func(path string)

// retireFailHook is a test seam: when set and it returns a non-nil error for an operation on a
// path, that step fails with the error instead of running. op is "remove" (unlinkRetired),
// "write" (writeRetireFile) or "sync" (syncRetireDir). Nil in production.
var retireFailHook atomic.Pointer[func(op, path string) error]

func retireFault(op, path string) error {
	if h := retireFailHook.Load(); h != nil {
		if err := (*h)(op, path); err != nil {
			return &os.PathError{Op: op, Path: path, Err: err}
		}
	}
	return nil
}

// unlinkRetired unlinks a retired segment's data file or a retire note: the two unlinks whose
// failure the note protocol has to survive.
func unlinkRetired(path string) error {
	if err := retireFault("remove", path); err != nil {
		return err
	}
	return os.Remove(path)
}

// writeRetireFile is writeFileSync for a retire note or a rewrite's marker.
func writeRetireFile(path string, data []byte) error {
	if err := retireFault("write", path); err != nil {
		return err
	}
	return writeFileSync(path, data)
}

// syncRetireDir is syncDir for the directory syncs that order a note or a marker against the
// renames and unlinks it covers.
func syncRetireDir(dir string) error {
	if err := retireFault("sync", dir); err != nil {
		return err
	}
	return syncDir(dir)
}

// finishPendingRetires deletes every segment file a note in shardDir names, with its sidecars, and
// then the note. Called during recovery before segments are loaded. A name that is not a segment
// file of this directory is ignored rather than trusted.
//
// A note that outlives this pass (a file or the note itself could not be removed) still names its
// files, and the next open deletes them again. So recovery must not load a file such a note names
// (skip), and the allocator must not hand out a number it names (maxNamed): a new segment under
// that number would be deleted at that later open. A note that cannot be read is an error, since
// what it names is unknown.
func finishPendingRetires(shardDir string) (skip map[string]bool, maxNamed uint64, err error) {
	entries, err := os.ReadDir(shardDir)
	if err != nil {
		return nil, 0, nil // loadShard's own ReadDir reports it
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), retireNoteSuffix) {
			continue
		}
		note := filepath.Join(shardDir, e.Name())
		body, err := os.ReadFile(note)
		if err != nil {
			return nil, 0, fmt.Errorf("read retire note %s: %w", note, err)
		}
		var names []string
		ok := true
		for _, name := range strings.Split(string(body), "\n") {
			name = strings.TrimSpace(name)
			if !isSegFileName(name) {
				continue
			}
			names = append(names, name)
			if err := unlinkRetired(filepath.Join(shardDir, name)); err != nil && !os.IsNotExist(err) {
				ok = false
			}
			_ = os.Remove(filepath.Join(shardDir, name+".idx"))
			_ = os.Remove(filepath.Join(shardDir, name+".kidx"))
		}
		if ok {
			if err := unlinkRetired(note); err == nil || os.IsNotExist(err) {
				continue
			}
		}
		for _, name := range names {
			var n uint64
			var d uint32
			if _, err := fmt.Sscanf(name, "seg-%d.d%d.dat", &n, &d); err == nil {
				maxNamed = max(maxNamed, n)
			}
			if _, err := os.Lstat(filepath.Join(shardDir, name)); err == nil {
				if skip == nil {
					skip = map[string]bool{}
				}
				skip[name] = true
			}
		}
	}
	return skip, maxNamed, nil
}

// isSegFileName reports whether name is exactly a live segment file name, seg-N.dK.dat.
func isSegFileName(name string) bool {
	if name == "" || strings.ContainsAny(name, `/\`) || !strings.HasSuffix(name, ".dat") {
		return false
	}
	var n uint64
	var d uint32
	if _, err := fmt.Sscanf(name, "seg-%d.d%d.dat", &n, &d); err != nil {
		return false
	}
	return name == fmt.Sprintf("seg-%d.d%d.dat", n, d)
}
