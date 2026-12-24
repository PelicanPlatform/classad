package collections

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

// lagModel is a consumer's copy of a watched collection: the version (attribute V) of each
// key it holds. apply checks that a key's versions never go backwards, which is what a
// watch that reorders events, or a catch-up that hands back an older version than the live
// stream already delivered, would show.
type lagModel struct {
	t       *testing.T
	mu      sync.Mutex
	state   map[string]int64
	synced  int
	resyncs int
	resets  int
	ended   bool
}

func newLagModel(t *testing.T) *lagModel { return &lagModel{t: t, state: map[string]int64{}} }

func (m *lagModel) apply(ev WatchEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch ev.Kind {
	case WatchUpsert:
		v, ok := ev.Ad.EvaluateAttrInt("V")
		if !ok {
			m.t.Errorf("upsert of %s has no V", ev.Key)
			return
		}
		if old, had := m.state[string(ev.Key)]; had && v < old {
			m.t.Errorf("key %s went back from V=%d to V=%d", ev.Key, old, v)
		}
		m.state[string(ev.Key)] = v
	case WatchDelete:
		delete(m.state, string(ev.Key))
	case WatchReset:
		m.resets++
		m.state = map[string]int64{}
	case WatchSynced:
		m.synced++
	case WatchResync:
		m.resyncs++
	}
}

func (m *lagModel) equals(want map[string]int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.state) != len(want) {
		return false
	}
	for k, v := range want {
		if m.state[k] != v {
			return false
		}
	}
	return true
}

func (m *lagModel) counts() (synced, resyncs, resets int, ended bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.synced, m.resyncs, m.resets, m.ended
}

// awaitModel waits for the consumer's copy to equal want, failing if the watch ends first.
func awaitModel(t *testing.T, m *lagModel, want map[string]int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !m.equals(want) {
		if _, resyncs, _, ended := m.counts(); ended || resyncs > 0 {
			t.Fatalf("watch ended (resyncs=%d) before the consumer caught up", resyncs)
		}
		if time.Now().After(deadline) {
			m.mu.Lock()
			got := len(m.state)
			m.mu.Unlock()
			t.Fatalf("consumer holds %d keys, want %d, and has not converged", got, len(want))
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// awaitSynced waits for the consumer to have applied n WatchSynced events. A catch-up's last
// data event comes before its Synced, so a consumer whose copy has just converged may not have
// reached the Synced yet; failing on the count at that instant reports a catch-up that ran as
// one that did not.
func awaitSynced(t *testing.T, m *lagModel, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		s, resyncs, _, ended := m.counts()
		if s >= n {
			return
		}
		if ended || resyncs > 0 {
			t.Fatalf("watch ended (resyncs=%d) with %d Synced, want %d", resyncs, s, n)
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d Synced after 10s, want %d", s, n)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (c *Collection) watcherCount() int {
	c.hub.mu.Lock()
	defer c.hub.mu.Unlock()
	return len(c.hub.watchers)
}

func lagBatch(t *testing.T, want map[string]int64, from, to int, v int64) []AdUpdate {
	t.Helper()
	b := make([]AdUpdate, 0, to-from)
	for i := from; i < to; i++ {
		b = append(b, AdUpdate{Key: wkey(i), Ad: mustAd(t, fmt.Sprintf(`[Id=%d; V=%d]`, i, v))})
		want[skey(i)] = v
	}
	return b
}

// watchBlockedAfterSync starts a watch from empty whose consumer applies events to a model,
// and stops reading after the first Synced until release is closed. Nothing drains the
// watcher's buffer while it is stopped, so a write made then that publishes more events
// than the buffer holds overflows it, every time.
func watchBlockedAfterSync(t *testing.T, ctx context.Context, c *Collection) (m *lagModel, synced <-chan struct{}, release chan<- struct{}, done <-chan struct{}) {
	t.Helper()
	seq, err := c.Watch(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	m = newLagModel(t)
	syncedCh := make(chan struct{})
	releaseCh := make(chan struct{})
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		first := true
		for ev := range seq {
			m.apply(ev)
			if ev.Kind == WatchSynced && first {
				first = false
				close(syncedCh)
				<-releaseCh
			}
		}
		m.mu.Lock()
		m.ended = true
		m.mu.Unlock()
	}()
	return m, syncedCh, releaseCh, doneCh
}

// TestWatchOverflowCatchesUpInPlace: a commit that publishes far more events than the
// watcher's buffer holds, made while the consumer is not reading, overflows the buffer. The
// watch must not end: it catches up from the last delivered cursor, every key reaches its
// final version in order, and the stream then carries live changes as before.
func TestWatchOverflowCatchesUpInPlace(t *testing.T) {
	t.Parallel()
	for _, coalesce := range []time.Duration{0, 5 * time.Millisecond} {
		t.Run(fmt.Sprintf("coalesce=%s", coalesce), func(t *testing.T) {
			t.Parallel()
			c := New(Options{Shards: 2, WatchHistory: 1024, WatchBuffer: 4, WatchCoalesce: coalesce})
			want := map[string]int64{}
			if err := c.Update(lagBatch(t, want, 0, 10, 0)); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			m, synced, release, done := watchBlockedAfterSync(t, ctx, c)
			<-synced

			// One commit of 300 keys (per shard, one commit each), then deletes, then a second
			// version of some keys: all while the consumer is stopped.
			if err := c.Update(lagBatch(t, want, 0, 300, 1)); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 300; i += 7 {
				if !c.Delete(wkey(i)) {
					t.Fatalf("delete k%d failed", i)
				}
				delete(want, skey(i))
			}
			if err := c.Update(lagBatch(t, want, 100, 200, 2)); err != nil {
				t.Fatal(err)
			}
			close(release)
			awaitModel(t, m, want)

			// The overflow ran a catch-up (a second Synced), not a reconnect.
			awaitSynced(t, m, 2)
			if s, r, resets, _ := m.counts(); s < 2 || r != 0 || resets != 1 {
				t.Fatalf("synced=%d resyncs=%d resets=%d: want a second Synced, no Resync, only the initial Reset", s, r, resets)
			}
			if n := c.watcherCount(); n != 1 {
				t.Fatalf("%d watchers registered after the catch-up, want 1 (the old one dropped)", n)
			}

			// Still live.
			if err := c.Put(wkey(1000), mustAd(t, `[Id=1000; V=7]`)); err != nil {
				t.Fatal(err)
			}
			want[skey(1000)] = 7
			awaitModel(t, m, want)

			cancel()
			<-done
			if n := c.watcherCount(); n != 0 {
				t.Fatalf("%d watchers registered after the watch ended, want 0", n)
			}
		})
	}
}

// TestWatchOverflowPastDeleteJournalResyncs: when the consumer fell so far behind that the
// deletes it missed are no longer journaled, an incremental catch-up cannot say what went
// away. The watch ends with Resync, as it always did, rather than Reset mid-stream.
func TestWatchOverflowPastDeleteJournalResyncs(t *testing.T) {
	t.Parallel()
	c := New(Options{Shards: 1, WatchHistory: 4, WatchBuffer: 4})
	want := map[string]int64{}
	if err := c.Update(lagBatch(t, want, 0, 50, 0)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m, synced, release, done := watchBlockedAfterSync(t, ctx, c)
	<-synced
	for i := 0; i < 30; i++ {
		if !c.Delete(wkey(i)) {
			t.Fatalf("delete k%d failed", i)
		}
	}
	close(release)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("watch did not end")
	}
	if _, r, resets, _ := m.counts(); r != 1 || resets != 1 {
		t.Fatalf("resyncs=%d resets=%d: want the watch to end with one Resync and no mid-stream Reset", r, resets)
	}
}

// TestWatchSlowConsumerConverges: a consumer slower than the writers overflows its buffer
// again and again. Each overflow costs a catch-up, not the stream: the watch stays open,
// only one watcher (one buffer) is ever registered for it, and once the writes stop the
// consumer holds exactly the collection's contents.
func TestWatchSlowConsumerConverges(t *testing.T) {
	t.Parallel()
	c := New(Options{Shards: 4, WatchHistory: 4096, WatchBuffer: 4})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	seq, err := c.Watch(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	m := newLagModel(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range seq {
			m.apply(ev)
			time.Sleep(100 * time.Microsecond)
		}
		m.mu.Lock()
		m.ended = true
		m.mu.Unlock()
	}()

	want := map[string]int64{}
	maxWatchers := 0
	for round := int64(1); round <= 30; round++ {
		lo := int(round*7) % 40
		if err := c.Update(lagBatch(t, want, lo, lo+20, round)); err != nil {
			t.Fatal(err)
		}
		if round%3 == 0 {
			k := lo + 1
			if c.Delete(wkey(k)) {
				delete(want, skey(k))
			}
		}
		maxWatchers = max(maxWatchers, c.watcherCount())
		time.Sleep(time.Millisecond)
	}
	awaitModel(t, m, want)
	if maxWatchers > 1 {
		t.Fatalf("%d watchers registered at once for one watch, want 1", maxWatchers)
	}
	if s, _, _, _ := m.counts(); s < 2 {
		t.Logf("synced=%d: the consumer kept up without overflowing", s)
	}
	cancel()
	<-done
}

// TestWatchCancelledEndsDespiteOverflow: once its ctx is cancelled a watch must end, even for
// a consumer that keeps ranging and relies on ctx alone (a server whose client went away drops
// what it is handed and keeps reading). Writers that overflow the watcher during every
// catch-up -- buf+1 keys written at each Synced, deterministically -- must not keep it
// catching up in place.
func TestWatchCancelledEndsDespiteOverflow(t *testing.T) {
	t.Parallel()
	for _, coalesce := range []time.Duration{0, 5 * time.Millisecond} {
		t.Run(fmt.Sprintf("coalesce=%s", coalesce), func(t *testing.T) {
			t.Parallel()
			const buf = 4
			c := New(Options{Shards: 1, WatchHistory: 1024, WatchBuffer: buf, WatchCoalesce: coalesce})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			seq, err := c.Watch(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			syncedAfterCancel, round := 0, 0
			for ev := range seq {
				if ev.Kind != WatchSynced {
					continue
				}
				if round > 0 {
					syncedAfterCancel++
				}
				if syncedAfterCancel >= 50 {
					break
				}
				cancel()
				round++
				b := make([]AdUpdate, 0, buf+1)
				for i := 0; i < buf+1; i++ {
					b = append(b, AdUpdate{Key: wkey(round*100 + i), Ad: mustAd(t, fmt.Sprintf(`[Id=%d; V=%d]`, i, round))})
				}
				if err := c.Update(b); err != nil {
					t.Fatal(err)
				}
			}
			if syncedAfterCancel > 0 {
				t.Fatalf("the watch ran %d catch-ups after its ctx was cancelled", syncedAfterCancel)
			}
		})
	}
}
