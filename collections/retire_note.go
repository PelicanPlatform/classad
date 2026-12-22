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
// and at open every note is consumed before the allocator's counter is derived from the files
// that remain.

// retireNoteSuffix ends a note's file name. A note is named after the first segment it lists,
// which is retired exactly once, so two notes never share a name.
const retireNoteSuffix = ".retiring"

// retireNote is the in-memory side of one note file: how many of the files it names are still on
// disk, plus one hold for the writer until the note itself is durable. Whoever releases the last
// count removes the file.
type retireNote struct {
	path string
	left atomic.Int32
}

func (n *retireNote) release() {
	if n.left.Add(-1) == 0 {
		_ = os.Remove(n.path)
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
// Reports false when the note could not be written. The caller then keeps whatever intent record
// it already has, so recovery can still finish the deletion.
func (sh *shard) noteRetired(segs []*segment) bool {
	if sh.segDir == "" {
		return true
	}
	n := &retireNote{}
	n.left.Store(1) // the writer's hold, released once the note is durable
	var names []string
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
	if err := writeFileSync(n.path, []byte(strings.Join(names, "\n"))); err != nil {
		_ = os.Remove(n.path)
		return false
	}
	n.release()
	return true
}

// retireNoteHook is a test seam: when set, it runs just before a note is written, with the note's
// path. Nil in production.
var retireNoteHook func(path string)

// finishPendingRetires deletes every segment file a note in shardDir names, with its sidecars, and
// then the note. Called during recovery before segments are loaded. A name that is not a segment
// file of this directory is ignored rather than trusted. A note that cannot be read is left for
// the next open.
func finishPendingRetires(shardDir string) {
	entries, err := os.ReadDir(shardDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), retireNoteSuffix) {
			continue
		}
		note := filepath.Join(shardDir, e.Name())
		body, err := os.ReadFile(note)
		if err != nil {
			continue
		}
		ok := true
		for _, name := range strings.Split(string(body), "\n") {
			name = strings.TrimSpace(name)
			if !isSegFileName(name) {
				continue
			}
			for _, p := range []string{name, name + ".idx", name + ".kidx"} {
				if err := os.Remove(filepath.Join(shardDir, p)); err != nil && !os.IsNotExist(err) && p == name {
					ok = false
				}
			}
		}
		if ok {
			_ = os.Remove(note)
		}
	}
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
