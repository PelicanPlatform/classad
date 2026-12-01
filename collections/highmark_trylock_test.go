package collections

import (
	"fmt"
	"testing"
	"time"
)

// A merge or retrain holds maintMu for its whole pass, and on an archive of small records that
// runs to tens of minutes. The seal-time size eviction used to wait for that lock on the
// appending goroutine, so every append that sealed a segment stopped until the pass ended. On a
// schedd mirror the appender is the job queue log tailer, which then stopped applying anything:
// ap2001's mirror sat at one offset for over twenty minutes behind a job_metrics merge.
//
// Appends must keep going while maintenance holds the lock, and the eviction they skipped must
// run as soon as the lock frees, without waiting for a maintenance tick.
func TestHighMarkDoesNotWaitForMaintenance(t *testing.T) {
	const ceiling = 400 << 10 // 400 KiB

	a, err := CreateArchive(ArchiveOptions{
		Dir:         t.TempDir(),
		SegmentSize: 1 << 14,
		ZoneAttrs:   []string{"T"},
		Retention:   Retention{EvictByAttr: "T", MaxBytes: ceiling, TargetBytes: ceiling * 3 / 4},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	// Stand in for a merge pass: hold the maintenance lock across the appends.
	a.c.maintMu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		appendEra(t, a, newEra, 6000) // far past the ceiling, sealing many segments
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		a.c.maintMu.Unlock()
		<-done
		t.Fatal("appends that sealed segments waited for the maintenance lock")
	}
	grown := a.Stats().UsedBytes
	if grown <= ceiling {
		a.c.maintMu.Unlock()
		t.Fatalf("archive at %d bytes never crossed the %d ceiling; the test proves nothing", grown, ceiling)
	}
	if !a.c.highMarkOwed.Load() {
		t.Error("an eviction skipped for a held lock was not left owed")
	}
	passes, _ := a.c.HighMarkStats()
	if passes != 0 {
		t.Errorf("%d high-mark passes ran while maintenance held the lock", passes)
	}
	a.c.maintMu.Unlock()

	// The next append settles it, seal or not.
	appendEra(t, a, newEra+6000, 1)
	if a.c.highMarkOwed.Load() {
		t.Error("the owed eviction was not settled at the first append after the lock freed")
	}
	if after := a.Stats().UsedBytes; after > ceiling {
		t.Errorf("archive still %d bytes against a %d ceiling after the owed eviction (was %d)", after, ceiling, grown)
	}
	if n := countMatching(t, a, fmt.Sprintf("T >= %d", newEra)); n == 0 {
		t.Error("the owed eviction emptied the archive")
	}
	// The exported pass still waits for the lock and finds nothing left to drop.
	if n, err := a.c.EvictOverHighMark(); err != nil || n != 0 {
		t.Errorf("EvictOverHighMark under the ceiling = (%d, %v), want (0, nil)", n, err)
	}
}
