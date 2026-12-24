package dbrpc

import (
	"context"
	"fmt"
	"testing"

	"github.com/PelicanPlatform/classad/db"
)

// TestWatchTableSurvivesBigCommit: a tail-from-now watch (WatchHead, then WatchTable) whose
// client is not reading when one transaction writes far more keys than the server-side
// watcher's buffer holds. The stream must stay open and carry every key, then the next
// change; it used to end with WatchResync before delivering any of them.
func TestWatchTableSurvivesBigCommit(t *testing.T) {
	cat, openErr := db.OpenCatalog(t.TempDir())
	if openErr != nil {
		t.Fatal(openErr)
	}
	s := NewServerCatalog(cat)
	defer cat.Close()
	defer s.Close()
	connect := func() *Client {
		cconn, sconn := netPipe()
		go func() { _ = s.ServeConnOpts(sconn, ServeOptions{Privileged: true}) }()
		return NewClient(cconn)
	}
	// The writes go over a connection of their own. One goroutine reads every frame of a
	// connection, so a call made on the watch's connection while nothing reads the watch
	// waits behind its frames forever.
	c, writer := connect(), connect()
	defer c.Close()
	defer writer.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := writer.CreateTable(ctx, "jobs"); err != nil {
		t.Fatal(err)
	}
	write := func(keys ...string) {
		t.Helper()
		tx, err := writer.BeginTable(ctx, "jobs")
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range keys {
			if err := tx.NewClassAd(ctx, k, fmt.Sprintf("Name = %q", k)); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	head, err := c.WatchHead(ctx, "jobs")
	if err != nil {
		t.Fatal(err)
	}
	events, stop, err := c.WatchTable(ctx, "jobs", head)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if reset, n, _ := syncWatch(t, events); reset || n != 0 {
		t.Fatalf("tail from head: reset=%v upserts=%d, want neither", reset, n)
	}

	const n = 3000
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("j%d", i)
	}
	write(keys...) // nothing reads events meanwhile
	write("last")

	// Read until every key has arrived, not until "last": per-key order is all a watch
	// promises, and a catch-up walks the shards in turn, so "last" can come first.
	seen := map[string]bool{}
	for len(seen) < n+1 {
		ev, ok := nextWatchEvent(t, events)
		if !ok {
			t.Fatalf("stream closed after %d of %d keys", len(seen), n)
		}
		switch db.WatchKind(ev.Kind) {
		case db.WatchResync:
			t.Fatalf("WatchResync after %d of %d keys", len(seen), n)
		case db.WatchUpsert:
			seen[ev.Key] = true
		}
	}
	for _, k := range append(keys, "last") {
		if !seen[k] {
			t.Fatalf("%s was never delivered", k)
		}
	}
}
