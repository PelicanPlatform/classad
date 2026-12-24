package db

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
)

// TestWatchBigCommitDoesNotEndWatch: one transaction that writes more keys than a watcher's
// live buffer holds (the default, 1024), committed while the watch is live but its consumer
// is not reading, must not end the watch. It used to end with WatchResync within
// milliseconds of the commit, having delivered nothing. Now every key arrives, and so does a
// later change, in whatever order across keys the catch-up walks them.
func TestWatchBigCommitDoesNotEndWatch(t *testing.T) {
	t.Parallel()
	d, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	head, err := d.WatchCursor()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	seq, err := d.Watch(ctx, head)
	if err != nil {
		t.Fatal(err)
	}

	const n = 3000
	synced := make(chan struct{})
	release := make(chan struct{})
	type result struct {
		seen    map[string]bool
		resyncs int
		synceds int
	}
	got := make(chan result, 1)
	go func() {
		r := result{seen: map[string]bool{}}
		defer func() { got <- r }()
		for ev := range seq {
			switch ev.Kind {
			case WatchSynced:
				r.synceds++
				if r.synceds == 1 {
					close(synced)
					<-release
				}
			case WatchResync:
				r.resyncs++
				return
			case WatchUpsert:
				// Wait for every key, not for "last": per-key order is all a watch promises,
				// and a catch-up walks the shards in turn, so "last" can come before keys of
				// the big commit that sit in a later shard.
				r.seen[ev.Key] = true
				if len(r.seen) == n+1 {
					return
				}
			}
		}
	}()
	<-synced

	tx := d.Begin()
	for i := 0; i < n; i++ {
		ad := classad.New()
		ad.InsertAttr("Id", int64(i))
		tx.NewClassAd(fmt.Sprintf("k%d", i), ad)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := d.Put("last", classad.New()); err != nil {
		t.Fatal(err)
	}

	var r result
	select {
	case r = <-got:
	case <-time.After(30 * time.Second):
		t.Fatal("the watch did not deliver every key of the big commit and the change after it")
	}
	if r.resyncs != 0 {
		t.Fatalf("the watch ended with Resync after a %d-key commit", n)
	}
	for i := 0; i < n; i++ {
		if !r.seen[fmt.Sprintf("k%d", i)] {
			t.Fatalf("k%d of the %d-key commit was never delivered", i, n)
		}
	}
	if !r.seen["last"] {
		t.Fatal("the change after the big commit was never delivered")
	}
}
