package collections

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// committedGroupKeys names the committed groups, one sorted, lower-cased member list per group.
func committedGroupKeys(c *Collection) []string {
	st := c.schemaScan.Load()
	if st == nil {
		return nil
	}
	var out []string
	for k := range c.groupSetNames(st.groups) {
		out = append(out, strings.ReplaceAll(k, "\x00", ","))
	}
	slices.Sort(out)
	return out
}

func hasCtrGroup(keys []string) bool {
	for _, k := range keys {
		if strings.Contains(k, "ctrimage") {
			return true
		}
	}
	return false
}

// TestGroupRemovalNeedsTheStabilityGate: a committed group is removed only once it is missing from
// every one of the last GroupStabilityRuns derivations, as one is added only once it is in all of
// them. Every change to the committed set rewrites every columnarized segment, so a group dropped on
// the strength of one sample -- and re-added three derivations later -- rewrote the whole archive
// twice for nothing. On a production audit archive that happened every few hours.
func TestGroupRemovalNeedsTheStabilityGate(t *testing.T) {
	c := autoPromoteFixture(t, 0)
	defer c.Close()

	c.GroupSchemas(4096, 0)
	if !c.BuildAndEnableSchemaScan(4096, 8) {
		t.Skip("schema scan did not enable")
	}
	for pass := 0; pass < 12 && !hasCtrGroup(committedGroupKeys(c)); pass++ {
		c.GroupSchemas(4096, 0)
		c.BuildAndEnableSchemaScan(4096, 8)
	}
	before := committedGroupKeys(c)
	if !hasCtrGroup(before) {
		t.Skipf("the container group was never committed (%v); nothing to remove", before)
	}

	// Every ad loses the container bundle, so a fresh sample holds none of it. The recorded history
	// still holds it in each of its last three derivations.
	for i := range 3000 {
		ad, err := classad.Parse(fmt.Sprintf(`[ ClusterId=%d; ProcId=%d; Owner="user%d"; JobStatus=%d; RequestMemory=%d; RanStart=%d; RanEnd=%d; RanHost=%q; RanExit=%d ]`,
			i, i%10, i%7, i%6, (i%16)*1024, i, i+10, fmt.Sprintf("h%d", i%50), i%3))
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Put([]byte(fmt.Sprintf("%d.0", i)), ad); err != nil {
			t.Fatal(err)
		}
	}
	changes := len(c.GroupSchemaChanges())

	// A refresh with no new derivation recorded: only the fresh sample says the group is gone.
	c.BuildAndEnableSchemaScan(4096, 8)
	if got := committedGroupKeys(c); !slices.Equal(got, before) {
		t.Fatalf("one fresh sample changed the committed groups %v -> %v; the history still holds them", before, got)
	}
	if n := len(c.GroupSchemaChanges()); n != changes {
		t.Fatalf("a group change was recorded (%d -> %d) on the strength of one sample", changes, n)
	}

	// Derivations without the group accumulate. It stays while any of the last three holds it and
	// goes on the pass whose window holds none.
	runs := c.groupStabilityRuns()
	for pass := 1; pass <= runs+2; pass++ {
		c.GroupSchemas(4096, 0)
		c.BuildAndEnableSchemaScan(4096, 8)
		kept := hasCtrGroup(committedGroupKeys(c))
		switch {
		case pass < runs && !kept:
			t.Fatalf("pass %d: the group went while %d of the last %d derivations still held it", pass, runs-pass, runs)
		case pass >= runs && !kept:
			t.Logf("removed on pass %d: %v", pass, committedGroupKeys(c))
			return
		}
	}
	t.Fatalf("the group outlived %d derivations without it: %v", runs+2, committedGroupKeys(c))
}

// TestKeepCommittedGroupsPrefersTheCommittedMembers: a fresh derivation whose member set drifted from
// a committed group's (a member dropped out) is the same structure, so the committed group is kept
// exactly as committed rather than replaced -- a replacement changes the set and rewrites the archive.
func TestKeepCommittedGroupsPrefersTheCommittedMembers(t *testing.T) {
	c := autoPromoteFixture(t, 0)
	defer c.Close()
	for range 3 {
		c.GroupSchemas(4096, 0)
	}
	if !c.BuildAndEnableSchemaScan(4096, 8) {
		t.Skip("schema scan did not enable")
	}
	st := c.schemaScan.Load()
	var ctr *colGroup
	for _, g := range st.groups {
		if hasCtrGroup([]string{strings.ToLower(strings.Join(c.groupMemberNames(g), ","))}) {
			ctr = g
		}
	}
	if ctr == nil || len(ctr.ids) < 3 {
		t.Skipf("no three-member container group committed: %v", committedGroupKeys(c))
	}
	drifted := &colGroup{schema: ctr.schema, ids: ctr.ids[:len(ctr.ids)-1]}
	var fresh []*colGroup
	for _, g := range st.groups {
		if g == ctr {
			fresh = append(fresh, drifted)
		} else {
			fresh = append(fresh, g)
		}
	}
	got := c.keepCommittedGroups(st.schema, st.groups, fresh)
	if !c.sameGroupSet(got, st.groups) {
		t.Fatalf("drifted membership replaced the committed group: got %v", c.groupSetNames(got))
	}
	if !slices.Contains(got, ctr) {
		t.Fatal("the committed group object was not the one kept")
	}
}

// TestGroupStabilityRunsAtMostHistory: a gate longer than the kept history could never be met, so
// a group would never be added or removed; it is taken as the history length.
func TestGroupStabilityRunsAtMostHistory(t *testing.T) {
	for _, tc := range []struct{ set, want int }{
		{0, defaultGroupStabilityRuns}, {1, 1}, {groupHistoryMax, groupHistoryMax}, {groupHistoryMax + 24, groupHistoryMax},
	} {
		c := &Collection{groupStability: tc.set}
		if got := c.groupStabilityRuns(); got != tc.want {
			t.Errorf("GroupStabilityRuns %d: gate %d, want %d", tc.set, got, tc.want)
		}
	}
}
