package collections

import (
	"testing"
	"time"
)

// A merge pass is many merges, each seconds long on an archive of small records, and it used to
// hold maintMu across all of them. Retention, seal-time columnarizing and any other maintenance
// waited for the whole pass. Something blocked on maintMu must get it between two merges of the
// same pass, while the pass is still running.
func TestMergePassYieldsBetweenMerges(t *testing.T) {
	t.Parallel()
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	a := buildMergeArchive(t, t.TempDir(), 4000)
	defer a.Close()
	before := allClusterIDs(t, a)

	opts := MergeOptions{TargetSegmentBytes: -1, TargetSegments: 4, TriggerSegments: 8, MinMergeBytes: 1, MaxRun: 2, KeepRecent: 2}
	done := make(chan int)
	go func() { done <- a.MergePass(opts) }()

	// Wait for the pass to be under way, then queue for the lock it holds.
	deadline := time.Now().Add(30 * time.Second)
	for {
		p := a.c.MaintProgress()
		if p.Active && p.Phase == MaintMerge {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the merge pass never started")
		}
		time.Sleep(time.Millisecond)
	}
	a.c.maintMu.Lock()
	p := a.c.MaintProgress()
	a.c.maintMu.Unlock()
	merges := <-done

	if merges < 2 {
		t.Fatalf("the pass did %d merges; the test needs several", merges)
	}
	if !p.Active || p.Phase != MaintMerge || p.Done >= merges {
		t.Errorf("got maintMu only after the pass: progress %+v, pass did %d merges", p, merges)
	}
	if got := allClusterIDs(t, a); !equalIDs(got, before) {
		t.Fatalf("records changed: %d, want %d", len(got), len(before))
	}
}
