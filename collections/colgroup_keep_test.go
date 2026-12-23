package collections

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeGroupHistory replaces the collection's persisted derivations with derivs.
func writeGroupHistory(t *testing.T, c *Collection, derivs [][][]string) {
	t.Helper()
	rec := persistedGroupSchemas{Version: groupSchemaVersion}
	for _, d := range derivs {
		var e persistedGroupDeriv
		for _, g := range d {
			e.Groups = append(e.Groups, GroupSchemaEntry{Attrs: g})
		}
		rec.History = append(rec.History, e)
	}
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.dir, groupSchemaFile), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func groupOf(c *Collection, names ...string) *colGroup {
	g := &colGroup{}
	for _, n := range names {
		g.ids = append(g.ids, c.intern.Intern(n))
	}
	return g
}

// memberList is each group's member names, lowercased, in order.
func memberList(c *Collection, groups []*colGroup) []string {
	var out []string
	for _, g := range groups {
		var names []string
		for _, id := range g.ids {
			n, _ := c.schemaFieldName(id)
			names = append(names, strings.ToLower(n))
		}
		out = append(out, strings.Join(names, ","))
	}
	return out
}

func keepFixture(t *testing.T) (*Collection, *adSchema) {
	t.Helper()
	c := autoPromoteFixture(t, 0)
	t.Cleanup(func() { _ = c.Close() })
	c.GroupSchemas(4096, 0)
	if !c.BuildAndEnableSchemaScan(4096, 8) {
		t.Fatal("fixture: no schema scan")
	}
	return c, c.schemaScan.Load().schema
}

// TestKeepCommittedGroupsWithoutHistory: with no readable history there is no evidence a committed
// group is gone, so every one stays and fresh groups only fill free slots.
func TestKeepCommittedGroupsWithoutHistory(t *testing.T) {
	c, base := keepFixture(t)
	if err := os.Remove(filepath.Join(c.dir, groupSchemaFile)); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	got := c.keepCommittedGroups(base, []*colGroup{groupOf(c, "KqA", "KqB")}, []*colGroup{groupOf(c, "KqX", "KqY")})
	names := memberList(c, got)
	if len(got) != 2 || names[0] != "kqa,kqb" {
		t.Fatalf("got %v; want the committed group kept and the fresh one added", names)
	}
}

// TestKeepCommittedGroupsFillsDisjointSlots: fresh groups take free slots only when disjoint from
// the kept ones, and never past the group count. A committed group whose member the base schema now
// carries is dropped, as is a nil entry.
func TestKeepCommittedGroupsFillsDisjointSlots(t *testing.T) {
	c, base := keepFixture(t)
	k := c.groupSchemaCountOrDefault()
	if len(base.fields) == 0 {
		t.Fatal("fixture: empty base schema")
	}
	baseName, ok := c.schemaFieldName(base.fields[0].id)
	if !ok {
		t.Fatal("fixture: unnamed base field")
	}
	h := [][]string{{"KqA", "KqB"}, {"KqC", "KqD"}, {baseName, "KqE"}}
	writeGroupHistory(t, c, [][][]string{h, h, h})
	committed := []*colGroup{groupOf(c, "KqA", "KqB"), nil, groupOf(c, baseName, "KqE"), groupOf(c, "KqC", "KqD")}
	fresh := []*colGroup{groupOf(c, "KqB", "KqX", "KqY", "KqZ")} // shares KqB, too little to be the same group
	for i := range k + 2 {
		fresh = append(fresh, groupOf(c, fmt.Sprintf("Kf%d1", i), fmt.Sprintf("Kf%d2", i)))
	}
	got := c.keepCommittedGroups(base, committed, fresh)
	names := memberList(c, got)
	if len(got) != k {
		t.Fatalf("%d groups, want %d: %v", len(got), k, names)
	}
	if names[0] != "kqa,kqb" || names[1] != "kqc,kqd" {
		t.Fatalf("committed groups not kept first: %v", names)
	}
	seen := map[uint32]bool{}
	for _, g := range got {
		for _, id := range g.ids {
			if seen[id] {
				t.Fatalf("groups overlap: %v", names)
			}
			seen[id] = true
			if base.hasField(id) {
				t.Fatalf("a group holds a base field: %v", names)
			}
		}
	}

	// More committed groups than slots: the first k stay.
	var many []*colGroup
	var hm [][]string
	for i := range k + 1 {
		a, b := fmt.Sprintf("Km%d1", i), fmt.Sprintf("Km%d2", i)
		many = append(many, groupOf(c, a, b))
		hm = append(hm, []string{a, b})
	}
	writeGroupHistory(t, c, [][][]string{hm, hm, hm})
	if got := c.keepCommittedGroups(base, many, nil); len(got) != k {
		t.Fatalf("%d committed groups kept, want %d", len(got), k)
	}
}

// TestSidecarSizeHintEmptyIndex: an index with no bitmaps still gets a usable hint.
func TestSidecarSizeHintEmptyIndex(t *testing.T) {
	if n := sidecarSizeHint(&segIndex{}); n <= 0 {
		t.Fatalf("hint %d", n)
	}
}
