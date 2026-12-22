package collections

import (
	"testing"
)

// seedPatched writes key whole, then patches it, so its current record is a delta.
func seedPatched(t *testing.T, c *Collection, key string) {
	t.Helper()
	tx := c.Begin()
	tx.Put([]byte(key), jobAd(1, nil))
	if r := tx.Commit(); r.Conflicted() {
		t.Fatal("seed conflicted")
	}
	patchInt(t, c, key, "JobStatus", 4)
	if !c.endsInDelta([]byte(key)) {
		t.Fatalf("%s does not end in a delta: nothing for the test to watch", key)
	}
}

func deleteKey(t *testing.T, c *Collection, key string) {
	t.Helper()
	tx := c.Begin()
	tx.Delete([]byte(key))
	if r := tx.Commit(); r.Committed != 1 {
		t.Fatalf("delete of %s not committed: %+v", key, r)
	}
}

func parkedCount(c *Collection) (retry, unresolved int) {
	c.collapseMu.Lock()
	defer c.collapseMu.Unlock()
	return len(c.collapseRetry), len(c.collapseUnresolved)
}

// A key parked for collapse and then deleted must stay deleted. The collapse merged every version
// at or below its snapshot without asking whether the newest was still visible, and wrote the
// result back as a whole record: the deleted key reappeared.
func TestCollapseDoesNotResurrectAParkedDeletedKey(t *testing.T) {
	for _, tc := range []struct {
		name string
		park func(*Collection, []byte)
		run  func(*Collection)
	}{
		{"retry", (*Collection).rememberCollapse, (*Collection).collapseParked},
		{"unresolved", (*Collection).rememberUnresolved, func(c *Collection) { c.collapseLiveChains(false) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := openDelta(t, 16)
			defer c.Close()
			seedPatched(t, c, "k.0")
			tc.park(c, []byte("k.0"))
			deleteKey(t, c, "k.0")

			tc.run(c)

			if ad, ok := c.Get([]byte("k.0")); ok {
				t.Fatalf("k.0 was deleted, and the collapse wrote it back: %v", ad)
			}
			if retry, unresolved := parkedCount(c); retry+unresolved != 0 {
				t.Errorf("a deleted key stayed parked (retry %d, unresolved %d)", retry, unresolved)
			}
		})
	}
}

// The key list a collapse works from is read before its snapshot is taken, so a delete can land in
// between. The collapse must find the key deleted at its snapshot and leave it so.
func TestCollapseSkipsAKeyDeletedBeforeItsSnapshot(t *testing.T) {
	c, _ := openDelta(t, 16)
	defer c.Close()
	seedPatched(t, c, "k.0")
	keys := c.liveDeltaKeys(false)
	if len(keys) != 1 {
		t.Fatalf("liveDeltaKeys = %q, want k.0 alone", keys)
	}
	deleteKey(t, c, "k.0")

	c.collapseKeys(keys)

	if ad, ok := c.Get([]byte("k.0")); ok {
		t.Fatalf("k.0 was deleted, and the collapse wrote it back: %v", ad)
	}
}

// A delete committed after the collapse's snapshot, while it holds the merged ad, must win: the
// collapse's commit conflicts, and its retry finds the key deleted.
func TestCollapseLosesToADeleteAfterItsSnapshot(t *testing.T) {
	c, _ := openDelta(t, 16)
	defer c.Close()
	seedPatched(t, c, "k.0")
	fired := false
	collapseRaceHook = func(key []byte) {
		if fired || string(key) != "k.0" {
			return
		}
		fired = true
		deleteKey(t, c, "k.0")
	}
	defer func() { collapseRaceHook = nil }()

	c.collapseLiveChains(false)

	if !fired {
		t.Fatal("the collapse never reached k.0's commit")
	}
	if ad, ok := c.Get([]byte("k.0")); ok {
		t.Fatalf("a delete after the collapse's snapshot lost to the collapse: %v", ad)
	}
	if retry, unresolved := parkedCount(c); retry+unresolved != 0 {
		t.Errorf("a deleted key stayed parked (retry %d, unresolved %d)", retry, unresolved)
	}
}
