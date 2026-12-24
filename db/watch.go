package db

import (
	"context"
	"iter"
	"sync"
	"syscall"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections"
)

// WatchKind classifies a watch event.
type WatchKind uint8

const (
	// WatchUpsert: key was added or updated; Ad holds its new value.
	WatchUpsert WatchKind = iota
	// WatchDelete: key was removed; Ad is nil.
	WatchDelete
	// WatchReset: discard prior state and rebuild from the upserts that follow (the
	// initial full replay, or a re-sync after the cursor fell out of retention). Key
	// and Ad are empty.
	WatchReset
	// WatchSynced: end of a catch-up/replay; the watcher is now live. Cursor is a durable
	// resume point (and, after a Reset, the point at which a shadow rebuild goes live). It
	// follows the initial catch-up, and again each catch-up a watch that fell behind runs
	// without ending. Key and Ad are empty.
	WatchSynced
	// WatchResync: the stream cannot continue; reconnect with the last persisted cursor
	// (which re-enters catch-up). A watch that only fell behind catches up in place and
	// does not end; see collections.WatchResync. Key and Ad are empty; no state is implied.
	WatchResync
)

// WatchResetReason says why a WatchReset was issued. It mirrors
// collections.WatchResetReason 1:1; see there for what each cause means and what an
// operator should do about it.
type WatchResetReason = collections.WatchResetReason

// The reasons, re-exported so a db caller need not import collections.
const (
	WatchResetNone          = collections.WatchResetNone
	WatchResetInitial       = collections.WatchResetInitial
	WatchResetEpoch         = collections.WatchResetEpoch
	WatchResetRetention     = collections.WatchResetRetention
	WatchResetAhead         = collections.WatchResetAhead
	WatchResetCursorInvalid = collections.WatchResetCursorInvalid
)

// WatchEvent is one change to the log. Cursor resumes a watch just after this event
// (survives reconnect / restart, so no change is missed).
type WatchEvent struct {
	Kind   WatchKind
	Key    string
	Ad     *classad.ClassAd // nil for a delete
	Cursor []byte
	// Stamp names this change in a clock shared by every shard, so two readers of the same
	// DB give the same change the same number. A server that owes its clients one
	// comparable version -- a Kubernetes resourceVersion, say -- takes it from here instead
	// of keeping a counter of its own, which would restart with the process and differ
	// between replicas.
	//
	// It is not a position: resuming is Cursor's job. Live events carry it; catch-up events
	// do not, and WatchSynced carries the watermark instead. See collections.WatchEvent for
	// what it does and does not order.
	Stamp uint64
	// Reason says why a WatchReset was issued; WatchResetNone on every other kind. A
	// consumer that treats every Reset alike cannot tell records it LOST (retention) from
	// records it is merely being re-sent (a restart, or its first subscribe).
	Reason WatchResetReason
}

// Watch streams changes committed after the given cursor (nil = from now). Cancel via
// ctx. Events arrive in commit order per key; see collections.Watch for the delivery
// and coalescing guarantees.
// WatchCursor returns an opaque cursor at the current head of the change log, so
// Watch(ctx, cursor) then streams only subsequent changes (no replay of current
// contents). Cheap; requires the store was opened with watch history.
func (db *DB) WatchCursor() ([]byte, error) { return db.c.WatchCursor() }

// WatchWatermark is the DB's closed watch clock: every change at or below it has been
// handed to every attached watcher, and nothing committed later will be stamped at or
// below it. It is what a catch-up has caught up TO, and the one value that is both
// comparable across shards and non-decreasing. 0 when the store has no watch.
func (db *DB) WatchWatermark() uint64 { return db.c.WatchWatermark() }

func (db *DB) Watch(ctx context.Context, cursor []byte) (iter.Seq[WatchEvent], error) {
	return db.watchAs(ctx, cursor, false)
}

// WatchRedacted is Watch for a watcher NOT entitled to sealed values: each event's ad is decoded with no
// key, so a sealed attribute arrives undefined. A watch has the longest exposure of any read path -- it
// streams ads continuously. See collections.Collection.WatchRedacted.
func (db *DB) WatchRedacted(ctx context.Context, cursor []byte) (iter.Seq[WatchEvent], error) {
	return db.watchAs(ctx, cursor, true)
}

func (db *DB) watchAs(ctx context.Context, cursor []byte, redact bool) (iter.Seq[WatchEvent], error) {
	watch := db.c.Watch
	if redact {
		watch = db.c.WatchRedacted
	}
	seq, err := watch(ctx, cursor)
	if err != nil {
		return nil, err
	}
	return func(yield func(WatchEvent) bool) {
		for ev := range seq {
			we := WatchEvent{Key: string(ev.Key), Ad: ev.Ad, Cursor: ev.Cursor, Stamp: ev.Stamp, Reason: ev.Reason}
			switch ev.Kind {
			case collections.WatchDelete:
				we.Kind = WatchDelete
			case collections.WatchReset:
				we.Kind = WatchReset
			case collections.WatchSynced:
				we.Kind = WatchSynced
			case collections.WatchResync:
				we.Kind = WatchResync
			}
			if !yield(we) {
				return
			}
		}
	}, nil
}

// Watcher is a watch whose readiness is signalled on a file descriptor -- for the C
// (DaemonCore) side, which registers the fd in its poll loop and, on wakeup, drains
// events with Next. Go writes a single wakeup byte when the queue goes non-empty
// (coalesced: the reader drains fully per wakeup). The fd is a pipe or eventfd the
// caller created and owns; Watcher never closes it.
type Watcher struct {
	cancel context.CancelFunc
	fd     int

	mu     sync.Mutex
	queue  []WatchEvent
	ready  bool // an unconsumed wakeup byte is outstanding
	closed bool
}

// NewWatcher starts watching db, signalling notifyFD when events are queued. cursor
// nil starts from now.
func NewWatcher(db *DB, notifyFD int, cursor []byte) (*Watcher, error) {
	ctx, cancel := context.WithCancel(context.Background())
	seq, err := db.Watch(ctx, cursor)
	if err != nil {
		cancel()
		return nil, err
	}
	w := &Watcher{cancel: cancel, fd: notifyFD}
	go func() {
		for ev := range seq { // ends when Stop cancels ctx
			w.enqueue(ev)
		}
	}()
	return w, nil
}

func (w *Watcher) enqueue(ev WatchEvent) {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.queue = append(w.queue, ev)
	signal := !w.ready
	w.ready = true
	w.mu.Unlock()
	if signal {
		// One byte is enough to wake a level/edge-triggered poll; the reader drains the
		// whole queue and clears ready via Next.
		_, _ = syscall.Write(w.fd, []byte{1}) //nolint:errcheck // a full pipe already holds a wakeup; a dead fd is the reader's problem
	}
}

// Next dequeues one event without blocking. ok is false when the queue is empty; the
// caller (having been woken via the fd) drains until ok is false.
func (w *Watcher) Next() (WatchEvent, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.queue) == 0 {
		w.ready = false // consumed the wakeup; a fresh enqueue will signal again
		return WatchEvent{}, false
	}
	ev := w.queue[0]
	w.queue = w.queue[1:]
	return ev, true
}

// Stop ends the watch. The notify fd is not closed (the caller owns it).
func (w *Watcher) Stop() {
	w.mu.Lock()
	w.closed = true
	w.queue = nil
	w.mu.Unlock()
	w.cancel()
}
