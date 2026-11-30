package collections

import (
	"fmt"
	"sort"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// TestCommittedGroupsSurviveReopen pins that a reopen keeps the committed group set. It used to
// start with none: every columnarized segment carrying groups compared stale against the empty set,
// convergence rewrote them without their groups, and auto-promotion then re-adopted the same set and
// convergence rewrote them all back -- the whole archive twice per restart. After a reopen the set
// must be the one committed before, no segment stale, and a maintenance pass must rewrite nothing.
func TestCommittedGroupsSurviveReopen(t *testing.T) {
	t.Parallel()
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	opts := ArchiveOptions{Dir: t.TempDir(), SegmentSize: 1 << 16, GroupSchemaCount: 4, GroupStabilityRuns: 1}
	a, err := CreateArchive(opts)
	if err != nil {
		t.Fatal(err)
	}
	base := func(i int) string {
		return fmt.Sprintf(`ClusterId=%d; ProcId=%d; Owner="user%d"; JobStatus=%d; RequestMemory=%d`,
			i, i%10, i%7, i%6, (i%16)*1024)
	}
	for i := range 6000 {
		var text string
		switch i % 3 {
		case 0:
			text = fmt.Sprintf(`[ %s; RanStart=%d; RanEnd=%d; RanHost="h%d"; RanExit=%d ]`, base(i), i, i+10, i%50, i%3)
		case 1:
			text = fmt.Sprintf(`[ %s; CtrImage="img%d"; CtrTag="t%d"; CtrDigest="d%d" ]`, base(i), i%20, i%5, i%100)
		default:
			text = fmt.Sprintf(`[ %s ]`, base(i))
		}
		ad, perr := classad.Parse(text)
		if perr != nil {
			t.Fatal(perr)
		}
		if err = a.Append(ad); err != nil {
			t.Fatal(err)
		}
	}
	// Derive, commit and converge, as maintenance does over several passes.
	for range 4 {
		a.GroupSchemas(4096, 0)
		a.BuildAndEnableSchemaScan(4096, 8)
	}
	a.c.waitColSeal()
	st := a.c.schemaScan.Load()
	if len(st.groups) == 0 {
		t.Fatal("setup: no group set was committed")
	}
	if sealed, col := colsealCensus(a.c); col != sealed || sealed < 4 {
		t.Fatalf("setup: %d of %d sealed segments columnarized", col, sealed)
	}
	if n := a.c.staleSegmentCount(st); n != 0 {
		t.Fatalf("setup: %d segments stale before the reopen", n)
	}
	want := a.c.groupSetNames(st.groups)
	rows := readAll(t, a.c, "true")
	sort.Strings(rows)
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}

	r, err := OpenArchive(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	st = r.c.schemaScan.Load()
	if st == nil {
		t.Fatal("no schema-scan state after reopen")
	}
	got := r.c.groupSetNames(st.groups)
	if len(got) != len(want) {
		t.Fatalf("reopened with %d committed groups, want %d", len(got), len(want))
	}
	for k := range want {
		if _, ok := got[k]; !ok {
			t.Errorf("committed group %q missing after reopen", k)
		}
	}
	if n := r.c.staleSegmentCount(st); n != 0 {
		t.Errorf("%d segments stale right after a reopen", n)
	}
	before := sealedSet(r.c)
	r.GroupSchemas(4096, 0)
	r.BuildAndEnableSchemaScan(4096, 8)
	r.c.waitColSeal()
	for seg := range sealedSet(r.c) {
		if !before[seg] {
			t.Errorf("a maintenance pass after the reopen rewrote a segment")
			break
		}
	}
	after := readAll(t, r.c, "true")
	sort.Strings(after)
	if len(after) != len(rows) {
		t.Fatalf("read %d rows after reopen, want %d", len(after), len(rows))
	}
	for i := range rows {
		if rows[i] != after[i] {
			t.Fatalf("row %d differs after reopen:\n got  %s\n want %s", i, after[i], rows[i])
		}
	}
}
