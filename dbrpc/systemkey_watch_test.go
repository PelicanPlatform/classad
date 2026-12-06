package dbrpc

import (
	"context"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/db"
)

// TestWatchSystemKeysGoToDaemonSessionsOnly: the marker CommitIdempotent writes is a system-keyed
// record. A watch on a READ or WRITE session skips its changes, as that session's scans and queries
// do; a DAEMON session's watch -- what a replica following the store reads -- and an in-process
// db.Watch carry it, so the replica converges to the whole table. Text and wire watches alike.
func TestWatchSystemKeysGoToDaemonSessionsOnly(t *testing.T) {
	d, err := db.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(d)
	defer func() { s.Close(); d.Close() }()
	open := func(opts ServeOptions) *Client {
		cconn, sconn := netPipe()
		go func() { _ = s.ServeConnOpts(sconn, opts) }()
		c := NewClient(cconn)
		t.Cleanup(func() { c.Close() })
		return c
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer := open(ServeOptions{})
	cursor, err := writer.WatchHead(ctx, DefaultTable)
	if err != nil {
		t.Fatal(err)
	}
	inproc, err := d.Watch(ctx, cursor)
	if err != nil {
		t.Fatal(err)
	}

	type watcher struct {
		name   string
		daemon bool
		keys   chan string // the keys its events named, through the sentinel "2.0"
	}
	var watchers []*watcher
	for _, sess := range []struct {
		name string
		opts ServeOptions
	}{
		{"read", ServeOptions{ReadOnly: true}},
		{"write", ServeOptions{}},
		{"daemon", ServeOptions{Privileged: true, IncludePrivate: true}},
	} {
		c := open(sess.opts)
		text, stopText, werr := c.WatchTable(ctx, DefaultTable, cursor)
		if werr != nil {
			t.Fatal(werr)
		}
		t.Cleanup(stopText)
		wire, stopWire, werr := c.WatchWireTable(ctx, DefaultTable, cursor)
		if werr != nil {
			t.Fatal(werr)
		}
		t.Cleanup(stopWire)
		tw := &watcher{name: sess.name + "/text", daemon: sess.opts.Privileged, keys: make(chan string, 64)}
		ww := &watcher{name: sess.name + "/wire", daemon: sess.opts.Privileged, keys: make(chan string, 64)}
		go func() {
			for ev := range text {
				tw.keys <- ev.Key
			}
		}()
		go func() {
			for ev := range wire {
				ww.keys <- ev.Key
			}
		}()
		watchers = append(watchers, tw, ww)
	}
	inprocKeys := make(chan string, 64)
	go func() {
		for ev := range inproc {
			inprocKeys <- ev.Key
		}
	}()
	watchers = append(watchers, &watcher{name: "in-process", daemon: true, keys: inprocKeys})

	tx, err := writer.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.NewClassAd(ctx, "1.0", "ClusterId = 1"); err != nil {
		t.Fatal(err)
	}
	if err = tx.CommitIdempotent(ctx, "k1"); err != nil {
		t.Fatal(err)
	}
	if tx, err = writer.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	if err = tx.NewClassAd(ctx, "2.0", "ClusterId = 2"); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	marker := idemMarkerKey("k1")
	for _, w := range watchers {
		sawMarker := false
		deadline := time.After(10 * time.Second)
	collect:
		for {
			select {
			case k := <-w.keys:
				if k == "2.0" {
					break collect
				}
				if db.IsSystemKey(k) {
					if k != marker {
						t.Errorf("%s: unexpected system key %q", w.name, k)
					}
					sawMarker = true
				}
			case <-deadline:
				t.Fatalf("%s: no event for the sentinel within 10s", w.name)
			}
		}
		if sawMarker != w.daemon {
			t.Errorf("%s: delivered the idempotency marker = %v, want %v", w.name, sawMarker, w.daemon)
		}
	}
}
